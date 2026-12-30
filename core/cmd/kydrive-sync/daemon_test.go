package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-desktop/core/brand"
	"github.com/Busnes-app/kydrive-desktop/core/engine"
	"github.com/zalando/go-keyring"
)

// start runs a daemon against srv in a temp home and returns it with a ctl caller.
func start(t *testing.T, srv *httptest.Server) (*daemon, func(method string, params, out any) error) {
	t.Helper()
	keyring.MockInit()
	dir := t.TempDir()
	// macOS caps socket paths at 104 bytes; t.TempDir names can exceed that.
	run, err := os.MkdirTemp("", "kyd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(run) })
	d, err := newDaemon(filepath.Join(dir, "config"), filepath.Join(dir, "KyDrive"), filepath.Join(run, "run", "sync.sock"))
	if err != nil {
		t.Fatal(err)
	}
	d.open = func(raw string) error {
		u, _ := url.Parse(raw)
		q := u.Query()
		go http.Get(q.Get("redirect") + "?code=c1&state=" + url.QueryEscape(q.Get("state")))
		return nil
	}
	ln, err := d.listen()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go d.serve(ctx, ln)
	t.Cleanup(func() { cancel(); ln.Close(); d.db.Close(); d.lock.Close() })
	return d, func(method string, params, out any) error {
		b, _ := json.Marshal(params)
		var raw json.RawMessage
		if err := call(d.sock, method, b, &raw); err != nil {
			return err
		}
		return json.Unmarshal(raw, out)
	}
}

// redeemUser is the account the test server's token exchange answers with.
var redeemUser atomic.Value

func init() { redeemUser.Store("alice") }

// selfRevoked counts DELETE /api/devices/self calls.
var selfRevoked atomic.Int32

// server answers the token exchange, self-revocation and a one-workspace list. A token
// redeemed with a key is refused unsigned, as KyDrive does (api/sign_test.go verifies signatures).
func server(t *testing.T) *httptest.Server {
	var keyed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if keyed.Load() && r.URL.Path != "/api/devices/token" && r.Header.Get("KyDrive-Signature") == "" {
			http.Error(w, `{"error":"Authentication required"}`, 401)
			return
		}
		switch r.URL.Path {
		case "/api/devices/token":
			sum := sha256.Sum256([]byte(r.FormValue("verifier")))
			if r.FormValue("code") != "c1" || len(base64.RawURLEncoding.EncodeToString(sum[:])) != 43 {
				http.Error(w, "{}", 400)
				return
			}
			keyed.Store(r.FormValue("publicKey") != "")
			io.WriteString(w, `{"token":"kyd_SECRETTOKEN","user":"`+redeemUser.Load().(string)+`","devices_url":"`+"http://"+r.Host+`/account"}`)
		case "/api/devices/self":
			if r.Method != "DELETE" || r.Header.Get("Authorization") != "Bearer kyd_SECRETTOKEN" {
				http.Error(w, "{}", 401)
				return
			}
			selfRevoked.Add(1)
			w.WriteHeader(204)
		case "/api/drive/workspaces":
			if r.Header.Get("Authorization") != "Bearer kyd_SECRETTOKEN" {
				http.Error(w, `{"error":"Authentication required"}`, 401)
				return
			}
			io.WriteString(w, `[{"id":"w1","name":"Docs","kind":"shared","role":"editor","head":0}]`)
		default:
			http.Error(w, "{}", 404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestSocketIsOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits; Windows relies on the per-user profile ACL")
	}
	d, _ := start(t, server(t))
	for _, p := range []string{d.sock, filepath.Dir(d.sock)} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s has mode %v", p, fi.Mode().Perm())
		}
	}
}

// The state database names every synced file, so a folder that was already there, open to
// others, is closed to them.
func TestStateFolderIsOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits; Windows relies on the per-user profile ACL")
	}
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	d, err := newDaemon(dir, filepath.Join(t.TempDir(), "KyDrive"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer d.db.Close()
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("mode %v, %v", fi.Mode().Perm(), err)
	}
}

// TestTokenOnlyInKeyring links through the daemon and checks the token and signing key reached
// the keyring and no file under the config directory, sync root or socket directory.
func TestTokenOnlyInKeyring(t *testing.T) {
	srv := server(t)
	d, ctl := start(t, srv)
	var out struct{}
	if err := ctl("Link", map[string]string{"Server": srv.URL, "Name": "laptop"}, &out); err != nil {
		t.Fatal(err)
	}
	tok, key, _, err := loadCredential(d.credentialID())
	if err != nil || tok != "kyd_SECRETTOKEN" || key == nil {
		t.Fatalf("keyring holds %q, key %v, %v", tok, key != nil, err)
	}
	enc, err := key.MarshalKeyring()
	if err != nil || enc == "" {
		t.Fatalf("MarshalKeyring: %q, %v", enc, err)
	}
	secrets := [][]byte{[]byte("SECRETTOKEN"), []byte(enc)}
	if key.Hybrid != nil {
		mldsaSeed, edSeed := key.Hybrid.Seeds()
		secrets = append(secrets, mldsaSeed, edSeed)
	}
	if key.P256 != nil {
		der, err := x509.MarshalPKCS8PrivateKey(key.P256)
		if err != nil {
			t.Fatal(err)
		}
		secrets = append(secrets, []byte(base64.StdEncoding.EncodeToString(der)), der)
	}
	var st Status
	if err := ctl("Status", struct{}{}, &st); err != nil || !st.Linked || st.Server != srv.URL {
		t.Fatalf("status %+v, %v", st, err)
	}
	d.db.Close()
	for _, dir := range []string{d.dir, d.root, filepath.Dir(d.sock)} {
		filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
			if err == nil && e.Type().IsRegular() {
				b, _ := os.ReadFile(p)
				for _, s := range secrets {
					if bytes.Contains(b, s) {
						t.Errorf("credential written to %s", p)
					}
				}
			}
			return nil
		})
	}
}

func TestLinkRefusesPlainHTTP(t *testing.T) {
	_, ctl := start(t, server(t))
	var out struct{}
	err := ctl("Link", map[string]string{"Server": "http://drive.example.com"}, &out)
	if err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("got %v", err)
	}
}

func TestUnlinkDeletesKeyringItem(t *testing.T) {
	selfRevoked.Store(0)
	srv := server(t)
	d, ctl := start(t, srv)
	var out struct{}
	if err := ctl("Link", map[string]string{"Server": srv.URL}, &out); err != nil {
		t.Fatal(err)
	}
	slot := d.credentialID()
	if err := ctl("Unlink", map[string]bool{"RemoveFiles": false}, &out); err != nil {
		t.Fatal(err)
	}
	if _, err := keyring.Get(keyringService, slot); err != keyring.ErrNotFound {
		t.Fatalf("keyring item survived unlink: %v", err)
	}
	if selfRevoked.Load() != 1 {
		t.Fatalf("unlink revoked the device %d times", selfRevoked.Load())
	}
	var st Status
	ctl("Status", struct{}{}, &st)
	if st.Linked {
		t.Fatal("still linked")
	}
}

func TestPauseAndWorkspaces(t *testing.T) {
	srv := server(t)
	_, ctl := start(t, srv)
	var out struct{}
	ctl("Link", map[string]string{"Server": srv.URL}, &out)
	var ws []Choice
	if err := ctl("Workspaces", struct{}{}, &ws); err != nil || len(ws) != 1 || ws[0].Name != "Docs" || ws[0].Chosen {
		t.Fatalf("workspaces %+v, %v", ws, err)
	}
	if err := ctl("Pause", map[string]bool{"Paused": true}, &out); err != nil {
		t.Fatal(err)
	}
	var st Status
	ctl("Status", struct{}{}, &st)
	if !st.Paused {
		t.Fatal("not paused")
	}
}

// A server that takes only encrypted files offers no workspace this app can sync.
func TestEncryptedOnlyServerOffersNoPlainWorkspace(t *testing.T) {
	srv := server(t)
	plain := srv.Config.Handler
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/settings" {
			io.WriteString(w, `{"e2e_only":true}`)
			return
		}
		plain.ServeHTTP(w, r)
	})
	_, ctl := start(t, srv)
	var out struct{}
	ctl("Link", map[string]string{"Server": srv.URL}, &out)
	var ws []Choice
	if err := ctl("Workspaces", struct{}{}, &ws); err != nil || len(ws) != 1 || !ws[0].Encrypted {
		t.Fatalf("workspaces %+v, %v", ws, err)
	}
}

// A file being added takes no lock and leaves a running pass alone: Pause still ends the pass.
func TestPauseEndsThePassWhileAFileIsAdded(t *testing.T) {
	srv := server(t)
	plain := srv.Config.Handler
	var hold atomic.Bool
	held, ended := make(chan struct{}, 8), make(chan struct{}, 8)
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hold.Load() && r.URL.Path == "/api/drive/workspaces" {
			held <- struct{}{}
			<-r.Context().Done() // a pass waiting for the server until it is cancelled
			ended <- struct{}{}
			return
		}
		plain.ServeHTTP(w, r)
	})
	d, ctl := start(t, srv)
	var out struct{}
	ctl("Link", map[string]string{"Server": srv.URL}, &out)
	if err := ctl("Choose", map[string][]string{"IDs": {"w1"}}, &out); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(d.root, "Docs"), 0o700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "new.txt")
	if err := os.WriteFile(src, []byte("n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wait := func(c chan struct{}, what string) {
		t.Helper()
		select {
		case <-c:
		case <-time.After(20 * time.Second):
			t.Fatal(what)
		}
	}
	hold.Store(true)
	over := make(chan struct{})
	go func() { defer close(over); d.pass(context.Background(), true) }()
	wait(held, "no pass started")
	if err := ctl("AddFile", map[string]string{"Workspace": "w1", "Path": "", "Source": src}, &out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(d.root, "Docs", "new.txt")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ended:
		t.Fatal("adding a file ended the pass")
	default:
	}
	if err := ctl("Pause", map[string]bool{"Paused": true}, &out); err != nil {
		t.Fatal(err)
	}
	wait(ended, "Pause did not end the pass")
	wait(over, "the pass did not return")
}

func TestSecondDaemonRefused(t *testing.T) {
	d, _ := start(t, server(t))
	other, err := newDaemon(d.dir, d.root, d.sock)
	if err != nil {
		t.Fatal(err)
	}
	defer other.db.Close()
	if ln, err := other.listen(); err == nil {
		ln.Close()
		t.Fatal("a second daemon took over the socket")
	}
}

func TestPlatformAndDeviceName(t *testing.T) {
	if p := platform(); p != "windows" && p != "macos" && p != "linux" {
		t.Fatalf("platform %q is not one the server accepts", p)
	}
	for in, want := range map[string]string{
		"laptop":                "laptop",
		"  a/b\\c\x00d  ":       "a-b-cd",
		strings.Repeat("é", 80): strings.Repeat("é", 50),
		"":                      brand.Device,
	} {
		if got := deviceName(in); got != want {
			t.Errorf("deviceName(%q) = %q, want %q", in, got, want)
		}
	}
}

// Two cores started together must not both run on one state directory, even when they
// reach the socket by different paths or both find it missing.
func TestSecondDaemonOnSameStateRefused(t *testing.T) {
	d, _ := start(t, server(t))
	run, err := os.MkdirTemp("", "kyd")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(run)
	other, err := newDaemon(d.dir, d.root, filepath.Join(run, "sync.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.db.Close()
	if ln, err := other.listen(); err == nil {
		ln.Close()
		t.Fatal("a second daemon started on the same state")
	}
}

// A link must not start while a wipe the server asked for is unfinished: it would drop the
// bindings the wipe still needs.
func TestLinkWaitsForAPendingWipe(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permission bits do not stop this user")
	}
	srv := server(t)
	d, ctl := start(t, srv)
	ro := filepath.Join(d.root, "Old", "ro")
	if err := os.MkdirAll(ro, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ro, "kept.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Chmod(ro, 0o555)
	defer os.Chmod(ro, 0o755)
	d.db.PutWorkspace(engine.Workspace{ID: "old", Name: "Old", Dir: "Old", Cursor: 5})
	synced(t, d, "old", "Old")
	d.db.Set("wipe", "confirmed")
	var out struct{}
	if err := ctl("Link", map[string]string{"Server": srv.URL}, &out); err == nil || !strings.Contains(err.Error(), "not all removed") {
		t.Fatalf("linked over an unfinished wipe: %v", err)
	}
	os.Chmod(ro, 0o755)
	if err := ctl("Link", map[string]string{"Server": srv.URL}, &out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(d.root, "Old")); !os.IsNotExist(err) {
		t.Fatalf("the wipe did not finish before the link: %v", err)
	}
}

// A bare token (a computer linked before signing) loads with no key; a damaged key is refused.
func TestCredentialFormats(t *testing.T) {
	keyring.MockInit()
	keyring.Set(keyringService, "https://old", "kyd_OLD")
	if tok, key, _, err := loadCredential("https://old"); err != nil || tok != "kyd_OLD" || key != nil {
		t.Fatalf("legacy item: %q %v %v", tok, key, err)
	}
	keyring.Set(keyringService, "https://bad", "kyd_X not-a-key")
	if _, _, _, err := loadCredential("https://bad"); err == nil {
		t.Fatal("damaged key accepted")
	}
}
