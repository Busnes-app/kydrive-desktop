package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Busnes-app/kydrive-desktop/core/api"
)

// remote is the server side of a test: the in-process fake, or a real kydrive-server.
type remote interface {
	URL() string
	Token() string
	Key() *api.SigningKey // nil: the fake does not check signatures
	NewWorkspace(t *testing.T, name string) string
	Put(t *testing.T, ws, path string, data []byte) // create or add a version, making folders
	Read(t *testing.T, ws, path string) ([]byte, bool)
	ID(t *testing.T, ws, path string) string
	Paths(t *testing.T, ws string) []string // live file paths
	Remove(t *testing.T, ws, path string)   // move to trash
	Rename(t *testing.T, ws, path, name string)
	DropAccess(t *testing.T, ws string)
	Revoke(t *testing.T, wipe bool)
}

// newRemote is the real-server harness (e2e_test.go) when KYDRIVE_SERVER_BIN is set. Tests that
// need fake-only controls use newFake directly.
var newRemote = func(t *testing.T) remote { return newFake(t) }

type env struct {
	t    *testing.T
	r    remote
	e    *Engine
	ws   string
	root string
	mono time.Duration // the engine's monotonic clock once counting() gave it one
}

// via sends the engine's requests to front (a test proxy) while they stay addressed, and
// signed, for the server's origin.
func (v *env) via(front string) {
	u, _ := url.Parse(front)
	v.e.API.HTTP = &http.Client{Transport: rehost{u.Host, &http.Transport{DisableKeepAlives: true}}}
}

type rehost struct {
	host string
	next http.RoundTripper
}

func (h rehost) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Host = h.host
	return h.next.RoundTrip(r)
}

var today = time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

func setup(t *testing.T, files map[string]string) *env {
	t.Helper()
	return setupOn(t, newRemote(t), files)
}

func setupOn(t *testing.T, r remote, files map[string]string) *env {
	t.Helper()
	ws := r.NewWorkspace(t, "Docs")
	for p, data := range files {
		r.Put(t, ws, p, []byte(data))
	}
	db, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	v := &env{t: t, r: r, ws: ws, root: t.TempDir()}
	v.e = &Engine{Root: v.root, Device: "laptop", DB: db, API: &api.Client{Base: r.URL(), Token: r.Token(), Key: r.Key(), HTTP: http.DefaultClient}, Now: func() time.Time { return today }}
	if err := v.e.Choose(context.Background(), []string{ws}); err != nil {
		t.Fatal(err)
	}
	v.sync()
	return v
}

func (v *env) sync() {
	v.t.Helper()
	if err := v.e.Sync(context.Background()); err != nil {
		v.t.Fatal(err)
	}
}

func (v *env) path(rel string) string { return filepath.Join(v.root, "Docs", filepath.FromSlash(rel)) }

// write changes a local file and backdates it so it counts as settled.
func (v *env) write(rel, data string) {
	v.t.Helper()
	p := v.path(rel)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
		v.t.Fatal(err)
	}
	old := time.Now().Add(-time.Minute - time.Duration(len(data))*time.Second)
	os.Chtimes(p, old, old)
}

func (v *env) read(rel string) string {
	v.t.Helper()
	b, err := os.ReadFile(v.path(rel))
	if err != nil {
		v.t.Fatal(err)
	}
	return string(b)
}

func (v *env) exists(rel string) bool {
	_, err := os.Lstat(v.path(rel))
	return err == nil
}

func (v *env) remote(rel string) string {
	v.t.Helper()
	b, ok := v.r.Read(v.t, v.ws, rel)
	if !ok {
		v.t.Fatalf("%s is not on the server", rel)
	}
	return string(b)
}

// The state database is the file at its path, whatever characters a folder above it has.
func TestStateInAFolderWithAnOddName(t *testing.T) {
	for _, name := range []string{"a#b", "100%", "a%41b", "a?mode=memory&b", "a b ü"} {
		if runtime.GOOS == "windows" && strings.Contains(name, "?") {
			continue
		}
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), name, "state.db")
			if err := os.Mkdir(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			for _, was := range []string{"", "kept"} {
				db, err := Open(file)
				if err != nil {
					t.Fatal(err)
				}
				var mode string
				err = errors.Join(db.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode))
				got := db.Get("x")
				err = errors.Join(err, db.Set("x", "kept"), db.Close())
				if fi, serr := os.Stat(file); err != nil || serr != nil || fi.Size() == 0 || got != was || mode != "wal" {
					t.Fatalf("%v, %v, read %q, want %q, journal %s", err, serr, got, was, mode)
				}
			}
		})
	}
}

// tree lists every regular file under dir, relative and slash-separated.
func tree(t *testing.T, dir string) []string {
	var out []string
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			rel, _ := filepath.Rel(dir, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	return out
}

// Unlink without removing files drops workspace records but keeps their directories. A new
// account's same-named workspace must not upload those retained files.
func TestChooseKeepsRetainedWorkspacePrivate(t *testing.T) {
	v := setup(t, map[string]string{"payroll.txt": "private previous account"})
	if err := v.e.DB.DropWorkspace(v.ws); err != nil { // Unlink(RemoveFiles: false)
		t.Fatal(err)
	}
	next := newRemote(t)
	ws := next.NewWorkspace(t, "Docs")
	v.e.API = &api.Client{Base: next.URL(), Token: next.Token(), Key: next.Key(), HTTP: http.DefaultClient}
	if err := v.e.Choose(context.Background(), []string{ws}); err != nil {
		t.Fatal(err)
	}
	v.sync()
	if b, ok := next.Read(t, ws, "payroll.txt"); ok {
		t.Fatalf("retained file uploaded to another account: %q", b)
	}
	if got := v.read("payroll.txt"); got != "private previous account" {
		t.Fatalf("retained file changed: %q", got)
	}
	current, err := v.e.DB.Workspaces()
	if err != nil || len(current) != 1 || current[0].Dir == "Docs" {
		t.Fatalf("new workspace reused retained directory: %+v, %v", current, err)
	}
	p := filepath.Join(v.root, current[0].Dir, "new.txt")
	if err := os.WriteFile(p, []byte("new account"), 0o600); err != nil {
		t.Fatal(err)
	}
	v.sync()
	if b, ok := next.Read(t, ws, "new.txt"); !ok || string(b) != "new account" {
		t.Fatalf("new workspace did not sync: %q, exists=%v", b, ok)
	}
}

func TestInitialSync(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "bee", "c.txt": "sea"})
	if v.read("a/b.txt") != "bee" || v.read("c.txt") != "sea" {
		t.Fatal("initial sync did not download")
	}
	fi, _ := os.Stat(v.path("c.txt"))
	if !fi.ModTime().Equal(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Fatalf("mtime %v, want the server's", fi.ModTime())
	}
	if got := tree(t, v.root); !slices.Equal(got, []string{"Docs/a/b.txt", "Docs/c.txt"}) {
		t.Fatalf("stray files: %v", got)
	}
}

func TestDownloadRejectsWrongDigest(t *testing.T) {
	f := newFake(t)
	f.corrupt = true
	v := setupOn(t, f, nil)
	v.r.Put(t, v.ws, "x.txt", []byte("hello"))
	v.e.Sync(context.Background())
	if got := tree(t, v.root); len(got) != 0 {
		t.Fatalf("corrupt download left %v", got)
	}
	f.corrupt = false
	v.sync()
	if v.read("x.txt") != "hello" {
		t.Fatal("retry did not download")
	}
}

func TestRemoteChanges(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "bee", "c.txt": "sea", "d.txt": "dee"})
	v.r.Put(t, v.ws, "c.txt", []byte("sea 2"))
	v.r.Rename(t, v.ws, "a", "z")
	v.r.Remove(t, v.ws, "d.txt")
	v.r.Put(t, v.ws, "new/e.txt", []byte("eee"))
	v.sync()
	if got := tree(t, v.path("")); !slices.Equal(got, []string{"c.txt", "new/e.txt", "z/b.txt"}) {
		t.Fatalf("local tree %v", got)
	}
	if v.read("c.txt") != "sea 2" {
		t.Fatal("remote edit not applied")
	}
}

func TestLocalChanges(t *testing.T) {
	v := setup(t, map[string]string{"keep.txt": "k", "edit.txt": "e", "move.txt": "m", "gone.txt": "g"})
	id := v.r.ID(t, v.ws, "move.txt")
	v.write("edit.txt", "edited")
	v.write("dir/new.txt", "new")
	os.Rename(v.path("move.txt"), v.path("dir/moved.txt"))
	os.Remove(v.path("gone.txt"))
	v.sync()
	if got := v.r.Paths(t, v.ws); !slices.Equal(got, []string{"dir/moved.txt", "dir/new.txt", "edit.txt", "keep.txt"}) {
		t.Fatalf("server paths %v", got)
	}
	if v.remote("edit.txt") != "edited" || v.remote("dir/new.txt") != "new" {
		t.Fatal("upload content wrong")
	}
	if v.r.ID(t, v.ws, "dir/moved.txt") != id {
		t.Fatal("a local move was not sent as a move")
	}
	v.sync()
	if got := v.r.Paths(t, v.ws); len(got) != 4 {
		t.Fatalf("second pass changed the server: %v", got)
	}
}

func TestUnsettledFileWaits(t *testing.T) {
	v := setup(t, nil)
	v.e.Settle = time.Hour
	os.WriteFile(v.path("busy.txt"), []byte("still writing"), 0o644)
	v.sync()
	if len(v.r.Paths(t, v.ws)) != 0 {
		t.Fatal("a file being written was uploaded")
	}
}

func TestIgnoreRules(t *testing.T) {
	v := setup(t, nil)
	for _, n := range []string{"~$doc.docx", ".~lock.a.odt#", "x.tmp", ".DS_Store", "Thumbs.db", "desktop.ini"} {
		v.write(n, "junk")
	}
	v.write("real.txt", "r")
	v.sync()
	if got := v.r.Paths(t, v.ws); !slices.Equal(got, []string{"real.txt"}) {
		t.Fatalf("server paths %v", got)
	}
}

func conflictName(base, ext string) string {
	return base + " (conflict from laptop 2026-10-18)" + ext
}

// TestConflictKeepsBoth: a stale local edit never overwrites the server's newer version, and
// the server's version never overwrites the local edit.
func TestConflictKeepsBoth(t *testing.T) {
	t.Run("remote change to a locally edited file", func(t *testing.T) {
		v := setup(t, map[string]string{"doc.txt": "v1"})
		v.r.Put(t, v.ws, "doc.txt", []byte("theirs"))
		v.write("doc.txt", "mine")
		v.sync()
		v.sync()
		checkBoth(t, v)
	})
	t.Run("refused upload", func(t *testing.T) {
		v := setup(t, map[string]string{"doc.txt": "v1"})
		v.write("doc.txt", "mine")
		v.r.Put(t, v.ws, "doc.txt", []byte("theirs"))
		// Push alone, as if the remote change landed after this pass read the feed.
		ws, _ := v.e.DB.Workspaces()
		if err := v.e.push(context.Background(), ws[0]); err != nil {
			t.Fatal(err)
		}
		v.sync()
		v.sync()
		checkBoth(t, v)
	})
}

// within fails the test if f has not returned in 10s: a retry loop must not hang the engine.
func within(t *testing.T, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("did not return within 10s")
	}
}

// TestConflictLongName: a conflict on a maximum-length name keeps both versions under a name
// that still fits the filesystem and the server, and the engine keeps working.
func TestConflictLongName(t *testing.T) {
	long := strings.Repeat("n", 251) + ".txt" // 255 bytes, the longest valid name
	v := setup(t, map[string]string{long: "v1"})
	v.r.Put(t, v.ws, long, []byte("theirs"))
	v.write(long, "mine")
	within(t, func() { v.e.Sync(context.Background()) })
	within(t, func() { v.e.Sync(context.Background()) })
	if v.read(long) != "theirs" || v.remote(long) != "theirs" {
		t.Fatalf("server version lost: %v", tree(t, v.path("")))
	}
	var copy string
	for _, p := range tree(t, v.path("")) {
		if p != long {
			copy = p
		}
	}
	if copy == "" || len(copy) > 255 || !strings.Contains(copy, "(conflict from laptop 2026-10-18)") || !strings.HasSuffix(copy, ".txt") {
		t.Fatalf("conflict copy %q (%d bytes)", copy, len(copy))
	}
	if v.read(copy) != "mine" || v.remote(copy) != "mine" {
		t.Fatal("local edit lost")
	}
	v.r.Put(t, v.ws, "after.txt", []byte("still syncing"))
	v.sync()
	if v.read("after.txt") != "still syncing" {
		t.Fatal("engine stopped syncing after the conflict")
	}
}

func TestFreePathFailsFast(t *testing.T) {
	var err error
	within(t, func() { _, err = freePath(filepath.Join(t.TempDir(), strings.Repeat("x", 300))) })
	if err == nil {
		t.Fatal("an unusable path was returned as free")
	}
}

func TestFitName(t *testing.T) {
	for _, c := range []struct{ stem, suffix, ext string }{
		{strings.Repeat("n", 251), " (2)", ".txt"},
		{strings.Repeat("é", 125), " (conflict from laptop 2026-10-18)", ".docx"}, // 2-byte runes
		{"a", " (2)", "." + strings.Repeat("e", 254)},                             // extension alone too long
	} {
		got := fitName(c.stem, c.suffix, c.ext)
		if len(got) > 255 || !utf8.ValidString(got) || !strings.Contains(got, c.suffix) {
			t.Errorf("fitName(%d-byte stem, %q, %d-byte ext) = %d bytes, valid=%v", len(c.stem), c.suffix, len(c.ext), len(got), utf8.ValidString(got))
		}
	}
	if got := fitName("short", " (2)", ".txt"); got != "short (2).txt" {
		t.Errorf("short name changed: %q", got)
	}
}

func checkBoth(t *testing.T, v *env) {
	t.Helper()
	c := conflictName("doc", ".txt")
	if v.read("doc.txt") != "theirs" || v.read(c) != "mine" {
		t.Fatalf("local: %v", tree(t, v.path("")))
	}
	if v.remote("doc.txt") != "theirs" || v.remote(c) != "mine" {
		t.Fatalf("server: %v", v.r.Paths(t, v.ws))
	}
	issues, _ := v.e.DB.Issues()
	if len(issues) == 0 || issues[0].Kind != "conflict" || issues[0].Path != c {
		t.Fatalf("conflict not listed: %+v", issues)
	}
}

func TestRemoteRemovalKeepsEdit(t *testing.T) {
	v := setup(t, map[string]string{"a/doc.txt": "v1", "a/other.txt": "o"})
	v.write("a/doc.txt", "mine")
	v.write("a/new.txt", "unuploaded")
	v.r.Remove(t, v.ws, "a")
	v.e.Settle = time.Hour // the edits stay unuploaded while the removal arrives
	v.sync()
	if v.exists("a") {
		t.Fatal("removed folder still here")
	}
	if got := tree(t, filepath.Join(v.root, "Unsynced")); !slices.Equal(got, []string{"Docs/a/doc.txt", "Docs/a/new.txt"}) {
		t.Fatalf("Unsynced holds %v", got)
	}
}

// TestLostAccessKeepsUnsynced: losing a workspace removes its synced copies but moves every
// unuploaded edit to Unsynced/.
func TestLostAccessKeepsUnsynced(t *testing.T) {
	v := setup(t, map[string]string{"a/synced.txt": "s", "edited.txt": "e"})
	v.e.Settle = time.Hour
	v.write("edited.txt", "my edit")
	v.write("a/new.txt", "new work")
	v.r.DropAccess(t, v.ws)
	v.counting()
	v.sync() // suspected: nothing goes yet
	if !v.exists("edited.txt") {
		t.Fatal("removed at the first sign")
	}
	v.passes(LostAfter + lostSpread + time.Minute)
	if v.exists("") {
		t.Fatalf("workspace folder still here: %v", tree(t, v.path("")))
	}
	unsynced := filepath.Join(v.root, "Unsynced", "Docs")
	if got := tree(t, unsynced); !slices.Equal(got, []string{"a/new.txt", "edited.txt"}) {
		t.Fatalf("Unsynced holds %v", got)
	}
	if b, _ := os.ReadFile(filepath.Join(unsynced, "edited.txt")); string(b) != "my edit" {
		t.Fatal("edit lost")
	}
	if ws, _ := v.e.DB.Workspaces(); len(ws) != 0 {
		t.Fatal("workspace still chosen")
	}
}

// TestWipeKeepsUnsynced: a revoke with wipe stops syncing, removes synced copies and keeps
// every unuploaded edit.
func TestWipeKeepsUnsynced(t *testing.T) {
	v := setup(t, map[string]string{"synced.txt": "s", "edited.txt": "e"})
	v.e.Settle = time.Hour
	v.write("edited.txt", "my edit")
	v.write("new.txt", "new work")
	v.r.Revoke(t, true)
	err := v.e.Sync(context.Background())
	if !errors.Is(err, ErrRevoked) {
		t.Fatalf("got %v, want ErrRevoked", err)
	}
	if got := tree(t, v.root); !slices.Equal(got, []string{"Unsynced/Docs/edited.txt", "Unsynced/Docs/new.txt"}) {
		t.Fatalf("after wipe: %v", got)
	}
}

func TestRevokeWithoutWipeKeepsFiles(t *testing.T) {
	v := setup(t, map[string]string{"synced.txt": "s"})
	v.r.Revoke(t, false)
	if err := v.e.Sync(context.Background()); !errors.Is(err, ErrRevoked) {
		t.Fatalf("got %v", err)
	}
	if v.read("synced.txt") != "s" {
		t.Fatal("files removed without a wipe")
	}
}

// TestLargeDeletePauses: deleting most of a workspace locally waits for the user.
func TestLargeDeletePauses(t *testing.T) {
	files := map[string]string{}
	for i := range 30 {
		files[fmt.Sprintf("f%02d.txt", i)] = "x"
	}
	v := setup(t, files)
	for i := range 25 {
		os.Remove(v.path(fmt.Sprintf("f%02d.txt", i)))
	}
	v.sync()
	if n := len(v.r.Paths(t, v.ws)); n != 30 {
		t.Fatalf("server has %d files; the guard did not hold", n)
	}
	ws, _ := v.e.DB.Workspaces()
	if ws[0].Deletes != 25 {
		t.Fatalf("held deletes %d", ws[0].Deletes)
	}
	t.Run("refuse restores", func(t *testing.T) {
		v.e.ConfirmDeletes(v.ws, false)
		v.sync()
		if got := tree(t, v.path("")); len(got) != 30 {
			t.Fatalf("local has %d files", len(got))
		}
	})
	t.Run("confirm deletes", func(t *testing.T) {
		for i := range 25 {
			os.Remove(v.path(fmt.Sprintf("f%02d.txt", i)))
		}
		v.sync()
		v.e.ConfirmDeletes(v.ws, true)
		v.sync()
		if n := len(v.r.Paths(t, v.ws)); n != 5 {
			t.Fatalf("server has %d files", n)
		}
	})
}

func TestSmallDeleteDoesNotPause(t *testing.T) {
	files := map[string]string{}
	for i := range 20 {
		files[fmt.Sprintf("f%02d.txt", i)] = "x"
	}
	v := setup(t, files)
	for i := range 20 {
		os.Remove(v.path(fmt.Sprintf("f%02d.txt", i)))
	}
	v.sync()
	if n := len(v.r.Paths(t, v.ws)); n != 0 {
		t.Fatalf("20 deletes were held: %d left", n)
	}
}

func TestNameHazards(t *testing.T) {
	v := setup(t, nil)
	v.e.CaseFold, v.e.WinNames = true, true
	for _, n := range []string{"Same.txt", "same.txt", "CON", "aux.txt", "trail.", "a<b", "ok.txt"} {
		v.r.Put(t, v.ws, n, []byte(n))
	}
	v.sync()
	if got := tree(t, v.path("")); len(got) != 2 || got[1] != "ok.txt" {
		t.Fatalf("local %v", got)
	}
	issues, _ := v.e.DB.Issues()
	var skipped []string
	for _, i := range issues {
		if i.Kind == "skipped" {
			skipped = append(skipped, i.Path)
		}
	}
	slices.Sort(skipped)
	if len(skipped) != 5 || !slices.Contains(skipped, "CON") || !slices.Contains(skipped, "a<b") {
		t.Fatalf("skipped %v", skipped)
	}
	v.sync()
	if n := len(v.r.Paths(t, v.ws)); n != 7 {
		t.Fatalf("a skipped item was removed from the server: %d left", n)
	}
}

func TestResnapshotAfterGone(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "a", "b.txt": "b"})
	v.r.Put(t, v.ws, "c.txt", []byte("c"))
	v.r.Remove(t, v.ws, "a.txt")
	f.floor = int64(len(f.log))
	v.sync()
	if got := tree(t, v.path("")); !slices.Equal(got, []string{"b.txt", "c.txt"}) {
		t.Fatalf("local %v", got)
	}
}

func TestWorkspaceFolders(t *testing.T) {
	v := setup(t, nil)
	// Distinct server names can normalize to one local folder name.
	second := v.r.NewWorkspace(t, "Docs.")
	third := v.r.NewWorkspace(t, "Unsynced")
	if err := v.e.Choose(context.Background(), []string{v.ws, second, third}); err != nil {
		t.Fatal(err)
	}
	ws, _ := v.e.DB.Workspaces()
	var dirs []string
	for _, w := range ws {
		dirs = append(dirs, w.Dir)
	}
	if !slices.Equal(dirs, []string{"Docs", "Docs (2)", "Unsynced (2)"}) {
		t.Fatalf("dirs %v", dirs)
	}
	v.r.Put(t, second, "x.txt", []byte("x"))
	v.sync()
	if b, _ := os.ReadFile(filepath.Join(v.root, "Docs (2)", "x.txt")); string(b) != "x" {
		t.Fatal("second workspace not synced")
	}
}

func TestUnchooseKeepsEdits(t *testing.T) {
	v := setup(t, map[string]string{"s.txt": "s"})
	v.e.Settle = time.Hour
	v.write("new.txt", "work")
	if err := v.e.Choose(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got := tree(t, v.root); !slices.Equal(got, []string{"Unsynced/Docs/new.txt"}) {
		t.Fatalf("after unchoose: %v", got)
	}
	if !strings.Contains(fmt.Sprint(v.r.Paths(t, v.ws)), "s.txt") {
		t.Fatal("unchoose touched the server")
	}
}

// TestUploadSurvivesDroppedConnection cuts the connection in the middle of the second chunk;
// the upload resumes from the server's offset.
func TestUploadSurvivesDroppedConnection(t *testing.T) {
	v := setup(t, nil)
	target, _ := url.Parse(v.r.URL())
	proxy := httputil.NewSingleHostReverseProxy(target)
	var puts atomic.Int32
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" && strings.HasPrefix(r.URL.Path, "/api/drive/upload-sessions/") {
			if puts.Add(1) == 2 {
				io.CopyN(io.Discard, r.Body, 1<<20)
				panic(http.ErrAbortHandler)
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	defer front.Close()
	v.via(front.URL)
	data := strings.Repeat("0123456789abcdef", 20<<16) // 20 MiB: three chunks
	v.write("big.bin", data)
	v.sync()
	if n := puts.Load(); n < 4 {
		t.Fatalf("%d chunk requests; the drop did not happen", n)
	}
	if v.remote("big.bin") != data {
		t.Fatal("server content differs")
	}
}

// TestServerNamesStayInside: a hostile or buggy server cannot make the engine write outside
// the workspace folder with names holding separators or dot segments.
func TestServerNamesStayInside(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, nil)
	f.mu.Lock()
	add := func(kind, parent, name string, data []byte) string {
		it := &fitem{id: f.id(), ws: v.ws, kind: kind, parent: parent, name: name, rev: 1, data: data, mtime: "2026-01-02T03:04:05Z"}
		f.items[it.id] = it
		f.record(v.ws, kind, it.id)
		return it.id
	}
	up := add("folder", "", "..", nil)
	add("file", up, "evil.txt", []byte("evil"))
	for _, n := range []string{"../evil.txt", `..\evil.txt`, "a/b", ".", "..", ""} {
		add("file", "", n, []byte("evil"))
	}
	f.mu.Unlock()
	v.sync()
	v.sync()
	outside := tree(t, filepath.Dir(v.root))
	for _, p := range outside {
		if strings.Contains(p, "evil") || !strings.HasPrefix(p, filepath.Base(v.root)+"/Docs/") && strings.Contains(p, filepath.Base(v.root)+"/") {
			t.Errorf("written outside the workspace folder: %s", p)
		}
	}
	issues, _ := v.e.DB.Issues()
	skipped := 0
	for _, i := range issues {
		if i.Kind == "skipped" {
			skipped++
		}
	}
	if skipped < 7 {
		t.Fatalf("%d skipped issues, want every refused name listed: %+v", skipped, issues)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, it := range f.items {
		if it.trashed {
			t.Errorf("%q was trashed on the server", it.name)
		}
	}
}

// TestSymlinkedParentRefused: a synced folder replaced locally by a symlink to elsewhere must
// not let a download land outside the root.
func TestSymlinkedParentRefused(t *testing.T) {
	v := setupOn(t, newFake(t), map[string]string{"a/one.txt": "1"})
	elsewhere := t.TempDir()
	os.RemoveAll(v.path("a"))
	if err := os.Symlink(elsewhere, v.path("a")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	v.r.Put(t, v.ws, "a/two.txt", []byte("2"))
	v.e.Sync(context.Background())
	if got := tree(t, elsewhere); len(got) != 0 {
		t.Fatalf("written through the symlink: %v", got)
	}
}
func TestAbsRefusesEscapes(t *testing.T) {
	e := &Engine{Root: t.TempDir()}
	w := Workspace{Dir: "Docs"}
	for _, rel := range []string{"../x", "a/../../x", "/etc/passwd", `..\x`} {
		if p, err := e.abs(w, rel); err == nil && !strings.HasPrefix(p, filepath.Join(e.Root, "Docs")+string(filepath.Separator)) {
			t.Errorf("abs(%q) = %q", rel, p)
		}
	}
	if p, err := e.abs(w, "a/b.txt"); err != nil || p != filepath.Join(e.Root, "Docs", "a", "b.txt") {
		t.Errorf("abs(a/b.txt) = %q, %v", p, err)
	}
}
