package engine

import (
	"context"
	"errors"
	"io/fs"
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

// editAside makes every copy moved aside in folder dir read content right after the move, as a
// program that had the file open does.
func (v *env) editAside(dir, content string) {
	v.t.Helper()
	testAfterAside = func() {
		as, _ := filepath.Glob(v.path(dir + "/" + asidePrefix + "*"))
		for _, a := range as {
			if err := os.WriteFile(a, []byte(content), 0o644); err != nil {
				v.t.Error(err)
			}
		}
	}
	v.t.Cleanup(func() { testAfterAside = nil })
}

// A move to Unsynced/ that fails leaves the file under its own name, not aside.
func TestFailedEvictLeavesNoAside(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "server"})
	v.editAside("a", "local edit")
	os.MkdirAll(filepath.Join(v.root, Unsynced), 0o755)
	readOnly(t, filepath.Join(v.root, Unsynced))
	if err := v.e.evict(Workspace{ID: v.ws, Dir: "Docs", Cursor: 0}, "a", deleteFacts{Cause: causeFeed}); err == nil {
		t.Fatal("an evict whose move failed passed")
	}
	if v.read("a/b.txt") != "local edit" {
		t.Fatalf("not under its own name: %v", tree(t, v.path("")))
	}
	if as, _ := v.e.DB.Asides(v.ws); len(as) != 0 {
		t.Fatalf("the record stayed: %v", as)
	}
}

// A leftover without a record (from a core before records were kept) may hold the only copy
// of an edit: it moves to Unsynced/ once, under a readable name with its type when that can be
// told, and is listed; it never uploads.
func TestLeftoverAsideIsKeptOnce(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "server"})
	v.write("a/"+asidePrefix+"9", "%PDF-1.4 an edit that exists nowhere else")
	v.write(asidePrefix+"7", "plain words")
	v.sync()
	v.sync()
	want := []string{"Docs/a/recovered-1.pdf", "Docs/recovered-1.txt"}
	if got := tree(t, filepath.Join(v.root, Unsynced)); !slices.Equal(got, want) {
		t.Fatalf("Unsynced holds %v, want %v", got, want)
	}
	if b, _ := os.ReadFile(filepath.Join(v.root, Unsynced, "Docs", "a", "recovered-1.pdf")); string(b) != "%PDF-1.4 an edit that exists nowhere else" {
		t.Fatalf("content %q", b)
	}
	if v.exists("a/"+asidePrefix+"9") || v.exists(asidePrefix+"7") || v.serverHasAside() {
		t.Fatalf("tree %v, server %v", tree(t, v.path("")), v.r.Paths(t, v.ws))
	}
	issues, err := v.e.DB.Issues()
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, i := range issues {
		if i.Kind == "unsynced" {
			listed = append(listed, i.Path)
		}
	}
	slices.Sort(listed)
	if !slices.Equal(listed, []string{"Unsynced/Docs/a/recovered-1.pdf", "Unsynced/Docs/recovered-1.txt"}) {
		t.Fatalf("listed %v", listed)
	}
}

// A file that appears at the real path just before the put back is never replaced: the aside
// goes to Unsynced/ instead.
func TestPutBackNeverReplaces(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "server"})
	ar := v.crashAside("a/b.txt")
	testBeforePutBack = func() { v.write("a/b.txt", "saved just now") }
	defer func() { testBeforePutBack = nil }()
	v.sync()
	if v.read("a/b.txt") != "saved just now" || v.exists(ar) {
		t.Fatalf("tree %v", tree(t, v.path("")))
	}
	if b, err := os.ReadFile(filepath.Join(v.root, Unsynced, "Docs", "a", "b.txt")); err != nil || string(b) != "server" {
		t.Fatalf("Unsynced: %q %v", b, err)
	}
}

// renameNew never replaces what is at its destination.
func TestRenameNewNeverReplaces(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	os.WriteFile(src, []byte("src"), 0o644)
	os.WriteFile(dst, []byte("dst"), 0o644)
	if err := renameNew(src, dst); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("renameNew onto a file: %v", err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "dst" {
		t.Fatal("replaced")
	}
	os.Remove(dst)
	if err := renameNew(src, dst); err != nil || !missing(src) {
		t.Fatalf("renameNew to a free name: %v", err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "src" {
		t.Fatal("not moved")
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
		v.e.evict(Workspace{ID: v.ws, Dir: "Docs", Cursor: 0}, "a", deleteFacts{Cause: causeFeed})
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

// Unchosen while a crashed aside can go nowhere (its name taken, Unsynced/ blocked): the
// binding and the aside's record stay, the workspace no longer counts as chosen, and a later
// pass recovers the file once Unsynced/ can take it.
func TestUnchooseKeepsAnUnrecoveredAside(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "server"})
	ar := v.crashAside("a/b.txt")
	os.WriteFile(v.path(ar), []byte("edited before the crash"), 0o644)
	v.write("a/b.txt", "saved since")
	unsynced := filepath.Join(v.root, Unsynced)
	os.MkdirAll(unsynced, 0o755)
	readOnly(t, unsynced)
	if err := v.e.Choose(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if as, _ := v.e.DB.Asides(v.ws); len(as) != 1 {
		t.Fatalf("the aside's record went: %v", as)
	}
	if ws, _ := v.e.DB.Workspaces(); len(ws) != 0 {
		t.Fatalf("still chosen: %v", ws)
	}
	if err := v.e.Sync(context.Background()); err == nil {
		t.Fatal("a pass that could not recover the aside passed")
	}
	os.Chmod(unsynced, 0o755)
	v.sync()
	var kept []string
	for _, n := range []string{"b.txt", "b (2).txt"} {
		b, _ := os.ReadFile(filepath.Join(unsynced, "Docs", "a", n))
		kept = append(kept, string(b))
	}
	if !slices.Equal(kept, []string{"edited before the crash", "saved since"}) {
		t.Fatalf("Unsynced holds %q; tree %v", kept, tree(t, v.root))
	}
	if v.exists(ar) {
		t.Fatal("the aside is still there")
	}
	if all, _ := v.e.DB.Bindings(); len(all) != 0 {
		t.Fatalf("the binding stayed: %v", all)
	}
}

// Release (an unlink that keeps files, a new link) puts a crashed aside back before it drops
// the binding with the record.
func TestReleasePutsAsidesBack(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "server"})
	ar := v.crashAside("a/b.txt")
	if err := v.e.Release(); err != nil {
		t.Fatal(err)
	}
	if v.read("a/b.txt") != "server" || v.exists(ar) {
		t.Fatalf("tree %v", tree(t, v.path("")))
	}
	if all, _ := v.e.DB.Bindings(); len(all) != 0 {
		t.Fatalf("bindings %v", all)
	}
}

// A wipe reaches a leaving workspace too.
func TestWipeTakesLeavingWorkspaces(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "server"})
	if err := v.e.DB.SetLeaving(v.ws, causeUnchoose); err != nil {
		t.Fatal(err)
	}
	if err := v.e.Wipe(); err != nil {
		t.Fatal(err)
	}
	if v.exists("a/b.txt") {
		t.Fatal("a leaving workspace's file outlived the wipe")
	}
	if all, _ := v.e.DB.Bindings(); len(all) != 0 {
		t.Fatalf("bindings %v", all)
	}
}

// An evict whose move to Unsynced/ fails puts the copy back without replacing a file saved at
// its name meanwhile; the aside, still recorded, is kept by a later pass.
func TestEvictPutBackNeverReplaces(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "server"})
	v.editAside("a", "local edit")
	unsynced := filepath.Join(v.root, Unsynced)
	os.MkdirAll(unsynced, 0o755)
	readOnly(t, unsynced)
	testBeforePutBack = func() { v.write("a/b.txt", "saved just now") }
	defer func() { testBeforePutBack = nil }()
	if err := v.e.evict(Workspace{ID: v.ws, Dir: "Docs", Cursor: 0}, "a", deleteFacts{Cause: causeFeed}); err == nil {
		t.Fatal("an evict whose move failed passed")
	}
	testBeforePutBack = nil
	if v.read("a/b.txt") != "saved just now" {
		t.Fatalf("the saved file was replaced: %q", v.read("a/b.txt"))
	}
	if as, _ := v.e.DB.Asides(v.ws); len(as) != 1 {
		t.Fatalf("records %v", as)
	}
	os.Chmod(unsynced, 0o755)
	v.sync()
	if b, err := os.ReadFile(filepath.Join(unsynced, "Docs", "a", "b.txt")); err != nil || string(b) != "local edit" {
		t.Fatalf("Unsynced: %q %v", b, err)
	}
}

// A leaving workspace still owns its folder name, even with the folder gone from disk.
func TestChooseAvoidsALeavingFolder(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "server"})
	if err := v.e.DB.SetLeaving(v.ws, causeUnchoose); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(v.path("")); err != nil {
		t.Fatal(err)
	}
	next := v.r.NewWorkspace(t, "Docs.") // another name, the same folder name
	if err := v.e.Choose(context.Background(), []string{next}); err != nil {
		t.Fatal(err)
	}
	if ws, _ := v.e.DB.Workspaces(); len(ws) != 1 || ws[0].ID != next || ws[0].Dir != "Docs (2)" {
		t.Fatalf("chosen %+v", ws)
	}
}
