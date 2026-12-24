package engine

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Busnes-app/kydrive-desktop/core/api"
)

// check asks what is encrypted, as a pass does first; for tests that call its later steps.
func (v *env) check() {
	v.t.Helper()
	k, err := v.e.API.Check(context.Background(), v.e.DB)
	if err != nil {
		v.t.Fatal(err)
	}
	p, err := k.Plain(v.ws)
	if err != nil {
		v.t.Fatal(err)
	}
	v.e.plain = map[string]*api.Plain{v.ws: p}
}

// filled is what every file under dir holds.
func filled(t *testing.T, dir string) map[string]string {
	out := map[string]string{}
	for _, rel := range tree(t, dir) {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		out[rel] = string(b)
	}
	return out
}

// sealing is a server in front of the fake whose workspace can become encrypted. It keeps every
// request whole and refuses plain files as KyDrive does.
type sealing struct {
	mu     sync.Mutex
	kind   string // "vault" or "server", once sealed is set
	sealed bool
	sealAt func(n int, r *http.Request) bool // seals before request n is answered
	sent   []string                          // every request: method, URL and body
	after  int                               // how many were sent when it was sealed
}

func (s *sealing) seal(kind string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kind, s.sealed, s.after = kind, true, len(s.sent)
}

func (s *sealing) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.sent)
}

func (v *env) sealing() *sealing {
	s := &sealing{}
	target, _ := url.Parse(v.r.URL())
	proxy := httputil.NewSingleHostReverseProxy(target)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		s.mu.Lock()
		if !s.sealed && s.sealAt != nil && s.sealAt(len(s.sent), r) {
			s.sealed, s.after = true, len(s.sent)+1 // this one was on its way
		}
		s.sent = append(s.sent, r.Method+" "+r.URL.RequestURI()+" "+string(body))
		sealed, kind := s.sealed, s.kind
		s.mu.Unlock()
		p := r.URL.Path
		files := strings.Contains(p, "/files/") || strings.Contains(p, "/folders") || strings.Contains(p, "/upload-sessions")
		switch {
		case p == "/api/settings":
			reply(w, 200, map[string]any{"e2e_only": sealed && kind == "server"})
		case sealed && kind == "vault" && p == "/api/drive/workspaces":
			reply(w, 200, []map[string]any{{"id": v.ws, "name": "Docs", "kind": "shared", "role": "editor", "vault": "v1", "head": 1}})
		case sealed && kind == "server" && files:
			reply(w, 403, map[string]string{"error": "This service stores only end-to-end encrypted files. Use the KyDrive app.", "code": "e2e_only"})
		case sealed && files && r.Method != "GET" && r.Method != "DELETE":
			reply(w, 409, map[string]string{"error": "This workspace is end-to-end encrypted"})
		default:
			proxy.ServeHTTP(w, r)
		}
	}))
	v.t.Cleanup(front.Close)
	v.via(front.URL)
	return s
}

// pending leaves one of everything a push would send. Nothing of it may reach the server.
func (v *env) pending() {
	v.write("edited.txt", "PRIVATE edit")
	v.write("PRIVATE new.txt", "PRIVATE new")
	v.write("PRIVATE folder/in.txt", "PRIVATE in a folder")
	if err := os.Rename(v.path("old name.txt"), v.path("PRIVATE name.txt")); err != nil {
		v.t.Fatal(err)
	}
	if err := os.Remove(v.path("deleted.txt")); err != nil {
		v.t.Fatal(err)
	}
}

var sealedFiles = map[string]string{"edited.txt": "before", "old name.txt": "moved", "deleted.txt": "deleted", "still.txt": "still"}

func (v *env) unsent() (int, bool) {
	v.t.Helper()
	on, n, err := v.e.DB.Encrypted(v.ws)
	if err != nil {
		v.t.Fatal(err)
	}
	return n, on
}

// A synced workspace, or its server, is encrypted from one pass to the next: that pass and all
// later ones ask only for the list and the settings, the disk stays as it is, and what waits is
// counted and listed. It stays so after a restart and if the server takes it back.
func TestSealedWorkspaceSendsAndFetchesNothing(t *testing.T) {
	for _, kind := range []string{"vault", "server"} {
		t.Run(kind, func(t *testing.T) {
			v := setupOn(t, newFake(t), sealedFiles)
			s := v.sealing()
			v.pending()
			v.r.Put(t, v.ws, "still.txt", []byte("the server's newer version")) // and nothing comes
			before := filled(t, v.path(""))
			s.seal(kind)
			quiet := func(when string) {
				t.Helper()
				from := len(s.requests())
				v.sync()
				if err := v.e.Poll(context.Background()); err != nil {
					t.Fatal(err)
				}
				for _, r := range s.requests()[from:] {
					if f := strings.Fields(r); f[0] != "GET" || len(f) != 2 || !slices.Contains([]string{"/api/drive/workspaces", "/api/settings", "/api/drive/device"}, f[1]) {
						t.Errorf("%s: sent %q", when, r)
					}
				}
				if now := filled(t, v.path("")); fmt.Sprint(now) != fmt.Sprint(before) {
					t.Errorf("%s: the disk changed:\n%v\n%v", when, before, now)
				}
				// The renamed file is a new one to this app, as nothing was sent for it.
				if n, on := v.unsent(); !on || n != 4 {
					t.Errorf("%s: %d unsent, encrypted %v", when, n, on)
				}
				want := []string{"PRIVATE folder/in.txt", "PRIVATE name.txt", "PRIVATE new.txt", "edited.txt"}
				if got := v.waiting(); !slices.Equal(got, want) {
					t.Errorf("%s: listed %q", when, got)
				}
				if n := v.told("is encrypted now"); n != 1 {
					t.Errorf("%s: told %d times", when, n)
				}
			}
			quiet("first")
			v.reopen()
			quiet("after a restart")
			s.mu.Lock()
			s.sealed = false
			s.mu.Unlock()
			quiet("taken back by the server")
			v.wantList("", "PRIVATE folder/ readonly", "PRIVATE name.txt readonly", "PRIVATE new.txt readonly", "edited.txt readonly", "still.txt synced")

			// Unchosen, the copies are kept too: the server may have none any more.
			if err := v.e.Choose(context.Background(), nil); err != nil {
				t.Fatal(err)
			}
			for rel, data := range map[string]string{"edited.txt": "PRIVATE edit", "still.txt": "still", "PRIVATE new.txt": "PRIVATE new", "PRIVATE folder/in.txt": "PRIVATE in a folder", "PRIVATE name.txt": "moved"} {
				if b, err := os.ReadFile(filepath.Join(v.root, Unsynced, "Docs", rel)); err != nil || string(b) != data {
					t.Errorf("%s in Unsynced: %q %v", rel, b, err)
				}
			}
			// And it cannot be chosen again.
			if err := v.e.Choose(context.Background(), []string{v.ws}); !api.IsEncrypted(err) {
				t.Errorf("chosen: %v", err)
			}
			if v.chosen() {
				t.Error("an encrypted workspace was chosen")
			}
		})
	}
}

// Choosing an encrypted workspace by its ID is refused before anything else changes.
func TestSealedWorkspaceIsNotChosen(t *testing.T) {
	for _, kind := range []string{"vault", "server"} {
		v := setupOn(t, newFake(t), map[string]string{"a.txt": "a"})
		s := v.sealing()
		if err := v.e.Choose(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
		s.seal(kind)
		if err := v.e.Choose(context.Background(), []string{v.ws}); !api.IsEncrypted(err) || v.chosen() {
			t.Errorf("%s: %v, chosen %v", kind, err, v.chosen())
		}
	}
	// With one that syncs already, which stays, and one that is plain: neither changes.
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "a"})
	f.mu.Lock()
	f.vault = "v1"
	f.mu.Unlock()
	other := f.NewWorkspace(t, "Other")
	if err := v.e.Choose(context.Background(), []string{v.ws, other}); !api.IsEncrypted(err) || !strings.Contains(err.Error(), "Other") {
		t.Errorf("%v", err)
	}
	if ws, _ := v.e.DB.Workspaces(); len(ws) != 1 || ws[0].ID != v.ws || v.read("a.txt") != "a" {
		t.Errorf("%+v", ws)
	}
	if err := v.e.Choose(context.Background(), []string{v.ws}); err != nil {
		t.Errorf("the one it has: %v", err)
	}
}

// The workspace becomes encrypted before any one request of a pass. From then on nothing of a
// person's reaches the server but, at most, the one request that was already checked, which the
// server itself refuses; and no file is renamed, moved or lost for it.
func TestSealedInTheMiddleOfAPass(t *testing.T) {
	for _, kind := range []string{"vault", "server"} {
		for at := 0; ; at++ {
			v := setupOn(t, newFake(t), sealedFiles)
			s := v.sealing()
			s.kind = kind
			v.pending()
			v.r.Put(t, v.ws, "from the server.txt", []byte("news"))
			mine := filled(t, v.path(""))
			s.sealAt = func(n int, _ *http.Request) bool { return n == at }
			v.sync()
			s.mu.Lock()
			sealed, after := s.sealed, s.after
			s.mu.Unlock()
			if !sealed {
				if at < 12 {
					t.Fatalf("a pass of only %d requests", at)
				}
				break
			}
			v.sync()
			v.sync()
			late := 0
			for _, r := range s.requests()[after:] {
				if strings.HasPrefix(r, "GET ") || strings.HasPrefix(r, "DELETE /api/drive/upload-sessions/") {
					continue
				}
				if late++; late > 1 || strings.HasPrefix(r, "PUT /api/drive/upload-sessions/") && at < 4 {
					t.Errorf("%s at %d: sent %q", kind, at, r)
				}
			}
			now := filled(t, v.path(""))
			for rel, data := range mine {
				if now[rel] != data {
					t.Errorf("%s at %d: %s is %q, was %q", kind, at, rel, now[rel], data)
				}
			}
			noConflicts(t, v)
			if _, on := v.unsent(); !on {
				t.Errorf("%s at %d: not encrypted", kind, at)
			}
		}
	}
}

// A mark that cannot be stored lets nothing through.
func TestSealedButNotStored(t *testing.T) {
	v := setupOn(t, newFake(t), sealedFiles)
	s := v.sealing()
	v.pending()
	if _, err := v.e.DB.db.Exec(`CREATE TRIGGER full BEFORE INSERT ON config WHEN NEW.key LIKE 'sealed:%' BEGIN SELECT RAISE(FAIL,'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	s.seal("vault")
	if err := v.e.Sync(context.Background()); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Errorf("%v", err)
	}
	for _, r := range s.requests() {
		if !strings.HasPrefix(r, "GET ") {
			t.Errorf("sent %q", r)
		}
	}
}
