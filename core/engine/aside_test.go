package engine

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// crashAside leaves rel as a crash between an evict's move aside and its removal does: renamed
// aside, its real path recorded.
func (v *env) crashAside(rel string) string {
	v.t.Helper()
	ar := path.Join(path.Dir(rel), asidePrefix+"1")
	if err := v.e.DB.Set(asideKey(v.ws, ar), rel); err != nil {
		v.t.Fatal(err)
	}
	if err := os.Rename(v.path(rel), v.path(ar)); err != nil {
		v.t.Fatal(err)
	}
	return ar
}

// reopen reopens the state database, as a new core would.
func (v *env) reopen() {
	v.t.Helper()
	var seq int
	var name, file string
	if err := v.e.DB.db.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &file); err != nil {
		v.t.Fatal(err)
	}
	v.e.DB.Close()
	db, err := Open(file)
	if err != nil {
		v.t.Fatal(err)
	}
	v.t.Cleanup(func() { db.Close() })
	e := *v.e
	e.DB = db
	v.e = &e
}

func (v *env) serverHasAside() bool {
	return slices.ContainsFunc(v.r.Paths(v.t, v.ws), func(p string) bool { return strings.Contains(p, asidePrefix) })
}

// A copy a crash left aside is back under its own name at the next pass: never uploaded under
// the aside name, and never read as a delete of the real one.
func TestCrashedAsideGetsItsNameBack(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "server"})
	ar := v.crashAside("a/b.txt")
	v.sync()
	if v.read("a/b.txt") != "server" || v.exists(ar) {
		t.Fatalf("not put back: %v", tree(t, v.path("")))
	}
	if b, ok := v.r.Read(t, v.ws, "a/b.txt"); !ok || string(b) != "server" || v.serverHasAside() {
		t.Fatalf("the server lost the file or got the aside: %v", v.r.Paths(t, v.ws))
	}
	if as, _ := v.e.DB.Asides(v.ws); len(as) != 0 {
		t.Fatalf("the record stayed: %v", as)
	}
}

// Its name taken meanwhile, the aside goes to Unsynced/ under its real name.
func TestCrashedAsideWhoseNameIsTaken(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "server"})
	ar := v.crashAside("a/b.txt")
	os.WriteFile(v.path(ar), []byte("edited before the crash"), 0o644)
	v.write("a/b.txt", "saved since")
	v.sync()
	if b, err := os.ReadFile(filepath.Join(v.root, Unsynced, "Docs", "a", "b.txt")); err != nil || string(b) != "edited before the crash" {
		t.Fatalf("Unsynced: %q %v; tree %v", b, err, tree(t, v.root))
	}
	if v.read("a/b.txt") != "saved since" || v.exists(ar) || v.serverHasAside() {
		t.Fatalf("tree %v, server %v", tree(t, v.path("")), v.r.Paths(t, v.ws))
	}
}

// An evict that meets a crashed aside keeps an edit in it under its real name.
func TestEvictKeepsACrashedAsideUnderItsName(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "server"})
	ar := v.crashAside("a/b.txt")
	os.WriteFile(v.path(ar), []byte("edited before the crash"), 0o644)
	if err := v.e.Choose(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got := tree(t, filepath.Join(v.root, Unsynced)); !slices.Equal(got, []string{"Docs/a/b.txt"}) {
		t.Fatalf("Unsynced holds %v", got)
	}
}

// A move to Unsynced/ that fails leaves the file under its own name, not aside.
func TestFailedEvictLeavesNoAside(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "server"})
	v.write("a/b.txt", "local edit")
	os.MkdirAll(filepath.Join(v.root, Unsynced), 0o755)
	readOnly(t, filepath.Join(v.root, Unsynced))
	if err := v.e.evict(Workspace{ID: v.ws, Dir: "Docs", Cursor: 0}, "a"); err == nil {
		t.Fatal("an evict whose move failed passed")
	}
	if v.read("a/b.txt") != "local edit" {
		t.Fatalf("not under its own name: %v", tree(t, v.path("")))
	}
	if as, _ := v.e.DB.Asides(v.ws); len(as) != 0 {
		t.Fatalf("the record stayed: %v", as)
	}
}

// An aside name never uploads, even one left without a record (before records were kept).
func TestAsideNamesNeverUpload(t *testing.T) {
	v := setup(t, nil)
	v.write(asidePrefix+"9", "left by an older crash")
	v.sync()
	if v.serverHasAside() {
		t.Fatal("an aside name uploaded")
	}
}

// A crash right after the move aside: the next pass, in a new core, finds the real name.
func TestCrashRightAfterTheMoveAside(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "server"})
	testAfterAside = func() { panic("crash") }
	func() {
		defer func() { recover() }()
		v.e.evict(Workspace{ID: v.ws, Dir: "Docs", Cursor: 0}, "a")
	}()
	testAfterAside = nil
	if v.exists("a/b.txt") {
		t.Fatal("the crash came too early")
	}
	v.reopen()
	v.sync()
	if v.read("a/b.txt") != "server" || v.serverHasAside() {
		t.Fatalf("tree %v, server %v", tree(t, v.path("")), v.r.Paths(t, v.ws))
	}
}
