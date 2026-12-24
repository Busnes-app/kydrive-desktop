package engine

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// crashAside leaves rel as a crash between an evict's move aside and its removal does: renamed
// aside, its real path recorded.
func (v *env) crashAside(rel string) string { return v.crashAsideAs(rel, asidePrefix+"1") }

func (v *env) crashAsideAs(rel, name string) string {
	v.t.Helper()
	ar := path.Join(path.Dir(rel), name)
	root, err := os.OpenRoot(v.path(path.Dir(rel)))
	if err != nil {
		v.t.Fatal(err)
	}
	defer root.Close()
	if err := v.e.DB.PutAside(v.ws, ar, rel, v.rootMark(markRoot), fileID(root, path.Base(rel))); err != nil {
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

// rootMark asks f, rootID or markRoot, for the sync root's mark.
func (v *env) rootMark(f func(*os.Root) string) string {
	v.t.Helper()
	root, err := os.OpenRoot(v.root)
	if err != nil {
		v.t.Fatal(err)
	}
	defer root.Close()
	return f(root)
}

func isDir(p string) bool { fi, err := os.Lstat(p); return err == nil && fi.IsDir() }

// pull takes the disk of the sync root away, leaving nothing at its path or an empty mount
// point; the returned function connects it again.
func (v *env) pull(mountPoint bool) (back func()) {
	v.t.Helper()
	away := v.root + "-away"
	v.t.Cleanup(func() { os.RemoveAll(away) })
	if err := os.Rename(v.root, away); err != nil {
		v.t.Fatal(err)
	}
	if mountPoint {
		if err := os.Mkdir(v.root, 0o755); err != nil {
			v.t.Fatal(err)
		}
	}
	return func() {
		v.t.Helper()
		if err := os.RemoveAll(v.root); err != nil {
			v.t.Fatal(err)
		}
		if err := os.Rename(away, v.root); err != nil {
			v.t.Fatal(err)
		}
	}
}

// The disk of the sync root is pulled before a pass: every record stays, nothing is sent or made at the root's path, and with the disk back the edit has its
// real name. Another folder of the same name at that path is not the root either.
func TestAsideOnADiskPulled(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mount  bool
		folder bool // the workspace's folder exists at the mount point (made by another pass)
	}{
		{"nothing left", false, false},
		{"empty mount point", true, false},
		{"workspace folder at the mount point", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := setup(t, map[string]string{"a/b.txt": "server", "top.txt": "top"})
			v.write("a/b.txt", "edited")
			ar := v.crashAside("a/b.txt")
			back := v.pull(tc.mount)
			if tc.folder {
				if err := os.MkdirAll(v.path("a"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				err := v.e.Sync(context.Background())
				if err == nil || !strings.Contains(err.Error(), "disk connected") || !strings.Contains(err.Error(), filepath.Join("Docs", "a", "b.txt")) {
					t.Fatalf("pass without the disk: %v", err)
				}
				if as, err := v.e.DB.Asides(v.ws); err != nil || as[ar] != "a/b.txt" {
					t.Fatalf("records %v, %v", as, err)
				}
				if got := tree(t, v.root); len(got) != 0 {
					t.Fatalf("made without the disk: %v", got)
				}
				v.reopen()
			}
			if v.remote("a/b.txt") != "server" || v.remote("top.txt") != "top" {
				t.Fatal("something was sent without the disk")
			}
			back()
			v.sync()
			if v.read("a/b.txt") != "edited" || v.exists(ar) || v.remote("a/b.txt") != "edited" {
				t.Fatalf("not recovered: %v", tree(t, v.root))
			}
			if _, err := os.Lstat(filepath.Join(v.root, rootMark)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("the mark stayed: %v", err)
			}
		})
	}
}

// Another folder takes the sync root's place while an aside is looked for, a copy with the aside
// and the mark in it too. The copy is not touched, and the record goes only once the aside itself
// has its name back.
func TestAsideWithItsDiskSwappedMeanwhile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps an open folder in its place")
	}
	for name, run := range map[string]func(e *Engine, w Workspace) error{
		"wipe":    func(e *Engine, _ Workspace) error { return e.StartWipe() },
		"release": func(e *Engine, _ Workspace) error { return e.StartRelease() },
		"pass":    func(e *Engine, w Workspace) error { return e.recoverAsides(w, false) },
		"evict":   func(e *Engine, w Workspace) error { return e.evict(w, "", deleteFacts{Cause: causeUnchoose}) },
	} {
		for _, taken := range []bool{false, true} { // its real name, so it goes to Unsynced/
			t.Run(name+", name taken="+strconv.FormatBool(taken), func(t *testing.T) {
				v := setup(t, map[string]string{"a/b.txt": "server", "top.txt": "top"})
				v.write("a/b.txt", "edited")
				v.crashAside("a/b.txt")
				if taken {
					v.write("a/b.txt", "another")
				}
				disk := v.root + "-disk"
				copyTree(t, v.root, v.root+"-copy")
				copied := contents(t, v.root+"-copy")
				testBeforeRecover = func() {
					testBeforeRecover = nil
					rename(t, v.root, disk)
					rename(t, v.root+"-copy", v.root)
				}
				t.Cleanup(func() { testBeforeRecover = nil })
				run(v.e, v.binding())
				if testBeforeRecover != nil {
					t.Fatal("not swapped")
				}
				if got := contents(t, v.root); !slices.Equal(got, copied) {
					t.Fatalf("the copy: %v, want %v", got, copied)
				}
				os.RemoveAll(v.root)
				rename(t, disk, v.root)
				if all, _ := v.e.DB.Bindings(); len(all) == 1 {
					run(v.e, v.binding())
				}
				edits := 0
				for _, c := range contents(t, v.root) {
					if strings.HasSuffix(c, "=edited") {
						edits++
					}
					if strings.Contains(c, asidePrefix) {
						t.Errorf("still aside: %s", c)
					}
				}
				if edits != 1 || len(v.asides()) != 0 {
					t.Fatalf("on the disk %v, recorded %v", contents(t, v.root), v.asides())
				}
			})
		}
	}
}

// Another folder is in the place of the workspace's when that is no longer chosen: a copy left
// aside in the real one is not forgotten, and the other one is not gone through.
func TestUnchooseKeepsAnAsideInAReplacedFolder(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "server"})
	v.write("a/b.txt", "edited")
	v.crashAside("a/b.txt")
	synced := v.swapped("", map[string]string{"mine.txt": "mine"})
	if err := v.e.Choose(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if err := v.e.Sync(context.Background()); err == nil || !strings.Contains(err.Error(), rootGone) || len(v.asides()) != 1 || v.read("mine.txt") != "mine" {
		t.Fatalf("%v, recorded %v, on disk %v", err, v.asides(), contents(t, v.root))
	}
	os.RemoveAll(v.path(""))
	rename(t, synced, v.path(""))
	if err := v.e.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := contents(t, v.root); !slices.Equal(got, []string{"Unsynced/Docs/a/b.txt=edited"}) || len(v.asides()) != 0 {
		t.Fatalf("on disk %v, recorded %v", got, v.asides())
	}
}

// Another folder, an empty one, is in the place of the workspace's, or of the one in it that holds
// a copy left aside, while the sync folder is the same. An ordinary pass doesn't take the copy for
// gone: its record stays, nothing is sent, and the copy has its name back once the folder is.
func TestPassKeepsAnAsideInAReplacedFolder(t *testing.T) {
	for _, rel := range []string{"", "a", "a/deep"} {
		for _, end := range []string{"back", "given up"} {
			t.Run(rel+" "+end, func(t *testing.T) {
				files := map[string]string{"a/deep/b.txt": "server", "a/2.txt": "2", "top.txt": "top"}
				v := setup(t, files)
				v.write("a/deep/b.txt", "edited")
				ar := v.crashAside("a/deep/b.txt")
				synced := v.swapped(rel, nil)
				for range 2 {
					if err := v.e.Sync(context.Background()); err == nil || !strings.Contains(err.Error(), rootGone) || len(v.asides()) != 1 {
						t.Fatalf("%v, recorded %v", err, v.asides())
					}
					v.server("while it is away", files)
					v.reopen()
				}
				if end == "given up" {
					mkdir(t, filepath.Join(v.root, rootGone))
					if err := v.e.Sync(context.Background()); err != nil || len(v.asides()) != 0 {
						t.Fatalf("%v, recorded %v", err, v.asides())
					}
					return
				}
				os.RemoveAll(v.path(rel))
				rename(t, synced, v.path(rel))
				v.sync()
				if v.read("a/deep/b.txt") != "edited" || v.exists(ar) || len(v.asides()) != 0 || v.remote("a/deep/b.txt") != "edited" {
					t.Fatalf("on disk %v, recorded %v", contents(t, v.root), v.asides())
				}
			})
		}
	}
}

// On a disk that doesn't say when a folder was made, an empty folder in the place of the one with
// the copy is not told apart from it. The copy is not taken for gone: it is named, the rest syncs,
// and it has its name back once its folder is. The workspace is not forgotten before.
func TestPassKeepsAnAsideInAFolderItCannotTell(t *testing.T) {
	for _, rel := range []string{"", "a", "a/deep"} {
		for _, end := range []string{"back", "given up"} {
			t.Run(rel+" "+end, func(t *testing.T) {
				v := setup(t, map[string]string{"a/deep/b.txt": "server", "a/2.txt": "2", "top.txt": "top"})
				unborn := func() { // every ID as such a disk gives it
					t.Helper()
					_, err := v.e.DB.db.Exec(`UPDATE items SET local_ctime=0 WHERE kind='folder'`)
					if rel != "" { // the workspace folder is on a disk that does
						if err != nil {
							t.Fatal(err)
						}
						return
					}
					id, _, _ := strings.Cut(v.e.DB.Get(folderKey(v.ws)), "-")
					if err := errors.Join(err, v.e.DB.Set(folderKey(v.ws), id+"-0")); err != nil {
						t.Fatal(err)
					}
				}
				v.write("a/deep/b.txt", "edited")
				ar := v.crashAside("a/deep/b.txt")
				synced := v.swapped(rel, nil)
				for range 2 {
					unborn()
					if err := v.e.recoverAsides(v.binding(), false); err != nil || len(v.asides()) != 1 {
						t.Fatalf("%v, recorded %v", err, v.asides())
					}
					issues, _ := v.e.DB.Issues()
					if len(issues) != 1 || issues[0].Path != "Docs/a/deep/b.txt" || !strings.Contains(issues[0].Detail, path.Base(ar)) {
						t.Fatalf("told %+v", issues)
					}
					if err := v.e.forget(v.binding()); err == nil || !strings.Contains(err.Error(), rootGone) || len(v.asides()) != 1 {
						t.Fatalf("forget: %v, recorded %v", err, v.asides())
					}
					v.reopen()
				}
				if end == "given up" {
					mkdir(t, filepath.Join(v.root, rootGone))
					if err := v.e.recoverAsides(v.binding(), false); err != nil || len(v.asides()) != 0 {
						t.Fatalf("%v, recorded %v", err, v.asides())
					}
					return
				}
				os.RemoveAll(v.path(rel))
				rename(t, synced, v.path(rel))
				if err := v.e.recoverAsides(v.binding(), false); err != nil {
					t.Fatal(err)
				}
				if issues, _ := v.e.DB.Issues(); v.read("a/deep/b.txt") != "edited" || v.exists(ar) || len(v.asides()) != 0 || len(issues) != 0 {
					t.Fatalf("on disk %v, recorded %v, told %+v", contents(t, v.root), v.asides(), issues)
				}
			})
		}
	}
}

// A copy of the folder that holds a copy left aside, elsewhere in the workspace, does not take the
// record while the folder itself is away. The copied file is kept in Unsynced/, and the edit has
// its name back once its folder is. Moved with its folder, the file takes its record along.
func TestCopiedAsideLeavesTheRecord(t *testing.T) {
	for _, how := range []string{"copied", "copied, no ID in the record", "moved"} {
		t.Run(how, func(t *testing.T) {
			v := setup(t, map[string]string{"a/b.txt": "server", "top.txt": "top"})
			v.write("a/b.txt", "edited")
			ar := v.crashAside("a/b.txt")
			if strings.Contains(how, "no ID") {
				if err := v.e.DB.Set(asideKey(v.ws, ar), v.rootMark(rootID)+"\na/b.txt"); err != nil {
					t.Fatal(err)
				}
			}
			disk := v.root + "-disk"
			if how == "moved" {
				rename(t, v.path("a"), v.path("z"))
			} else {
				copyTree(t, v.path("a"), v.path("z"))
				rename(t, v.path("a"), disk)
			}
			for range 2 {
				v.sync()
				if got := contents(t, filepath.Join(v.root, Unsynced)); !slices.Equal(got, []string{"Docs/z/recovered-1.txt=edited"}) {
					t.Fatalf("kept %v", got)
				}
				v.reopen()
			}
			if how == "moved" {
				if len(v.asides()) != 0 {
					t.Fatalf("recorded %v", v.asides())
				}
				return
			}
			if v.asides()[ar] != "a/b.txt" {
				t.Fatalf("recorded %v", v.asides())
			}
			os.RemoveAll(v.path("a"))
			rename(t, disk, v.path("a"))
			v.sync()
			if v.read("a/b.txt") != "edited" || v.exists(ar) || len(v.asides()) != 0 {
				t.Fatalf("on disk %v, recorded %v", contents(t, v.root), v.asides())
			}
		})
	}
}

// The folder with a copy left aside was copied, and the copy put in its place, as from a backup: what is
// in that is only a copy of the edit, so it stays as it is and the record waits for the real one,
// which can be newer. Whoever moved to a new disk for good says so, and the copy gets its name back.
func TestPassLeavesAnAsideInACopiedFolder(t *testing.T) {
	for _, rel := range []string{"", "a", "a/deep"} {
		for _, id := range []string{"its ID", "no ID"} { // in the record
			for _, end := range []string{"back", "given up"} {
				t.Run(rel+", "+id+", "+end, func(t *testing.T) {
					v := setup(t, map[string]string{"a/deep/b.txt": "server", "top.txt": "top"})
					v.write("a/deep/b.txt", "edited")
					ar := v.crashAside("a/deep/b.txt")
					if id == "no ID" {
						if err := v.e.DB.Set(asideKey(v.ws, ar), v.rootMark(rootID)+"\na/deep/b.txt"); err != nil {
							t.Fatal(err)
						}
					}
					disk := v.root + "-disk"
					copyTree(t, v.path(rel), v.root+"-copy")
					rename(t, v.path(rel), disk)
					rename(t, v.root+"-copy", v.path(rel))
					before := contents(t, v.path(""))
					for range 2 {
						if err := v.e.Sync(context.Background()); err == nil || !strings.Contains(err.Error(), rootGone) {
							t.Fatal(err)
						}
						if err := v.e.evict(v.binding(), "a", deleteFacts{Cause: causeFeed}); err == nil {
							t.Fatal("removed")
						}
						if got := contents(t, v.path("")); v.asides()[ar] != "a/deep/b.txt" || !slices.Equal(got, before) {
							t.Fatalf("recorded %v, on disk %v", v.asides(), got)
						}
						v.reopen()
					}
					want := "edited"
					if end == "given up" {
						mkdir(t, filepath.Join(v.root, rootGone))
					} else {
						os.RemoveAll(v.path(rel))
						rename(t, disk, v.path(rel))
						v.write(ar, "edited again, on the disk")
						want = "edited again, on the disk"
					}
					v.e.Sync(context.Background())
					if v.read("a/deep/b.txt") != want || v.exists(ar) || len(v.asides()) != 0 {
						t.Fatalf("on disk %v, recorded %v", contents(t, v.root), v.asides())
					}
				})
			}
		}
	}
}

// In the synced folder the file at an aside's name is the one left there, also if a program saved it as
// a new file.
func TestPassTakesAnAsideSavedAnew(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "server"})
	ar := v.crashAside("a/b.txt")
	v.write("new", "saved anew")
	rename(t, v.path("new"), v.path(ar))
	v.sync()
	if v.read("a/b.txt") != "saved anew" || v.exists(ar) || len(v.asides()) != 0 {
		t.Fatalf("on disk %v, recorded %v", contents(t, v.root), v.asides())
	}
}

// Every way a workspace ends keeps the record too while the disk is away. A person who knows
// that it is not coming back says so with a folder, which ends the wait and goes.
func TestAsideOnADiskThatIsGone(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "server"})
	ar := v.crashAside("a/b.txt")
	v.pull(true)
	if err := v.e.Choose(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if err := v.e.StartRelease(); err == nil {
		t.Fatal("released without the disk")
	}
	if as, err := v.e.DB.Asides(v.ws); err != nil || len(as) != 1 {
		t.Fatalf("records %v, %v", as, err)
	}
	gone := filepath.Join(v.root, rootGone)
	if err := os.Mkdir(gone, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := v.e.ResumeRelease(); err != nil {
		t.Fatal(err)
	}
	if ws, err := v.e.DB.Bindings(); err != nil || len(ws) != 0 {
		t.Fatalf("bindings %v, %v", ws, err)
	}
	issues, err := v.e.DB.Issues()
	if err != nil || !slices.ContainsFunc(issues, func(i Issue) bool {
		return i.Path == "Docs/a/b.txt" && strings.Contains(i.Detail, path.Base(ar))
	}) {
		t.Fatalf("the copy is not named: %+v, %v", issues, err)
	}
	if isDir(gone) {
		t.Fatal("the folder stayed and would speak for the next disk")
	}
}

// The folder an aside is in is away, as when a disk is mounted there: the rest syncs, with one note
// about the file, and with the folder back the edit has its real name.
func TestAsideWhoseFolderIsAway(t *testing.T) {
	for _, reader := range []bool{false, true} {
		t.Run("reader="+strconv.FormatBool(reader), func(t *testing.T) {
			v := setup(t, map[string]string{"d/a/b.txt": "server", "d/a/c.txt": "c", "top.txt": "top"})
			v.write("d/a/b.txt", "edited")
			ar := v.crashAside("d/a/b.txt")
			if reader {
				v.frontLists(nil, func(list []map[string]any) []map[string]any {
					for _, w := range list {
						w["role"] = "reader"
					}
					return list
				})
			}
			disk := v.root + "-disk"
			rename(t, v.path("d/a"), disk)
			notes := func() (n int) {
				issues, err := v.e.DB.Issues()
				if err != nil {
					t.Fatal(err)
				}
				for _, i := range issues {
					if i.Path == "Docs/d/a/b.txt" && strings.Contains(i.Detail, path.Base(ar)) {
						n++
					}
				}
				return n
			}
			for i := range 2 {
				v.r.Put(t, v.ws, "top.txt", []byte(strconv.Itoa(i)))
				if !reader {
					v.write("new.txt", strconv.Itoa(i))
				}
				v.sync()
				if v.read("top.txt") != strconv.Itoa(i) || !reader && v.remote("new.txt") != strconv.Itoa(i) {
					t.Fatalf("pass %d: the rest waits", i)
				}
				if as, err := v.e.DB.Asides(v.ws); err != nil || as[ar] != "d/a/b.txt" || notes() != 1 {
					t.Fatalf("pass %d: records %v, %v, told %d times", i, as, err, notes())
				}
				v.reopen()
			}
			os.RemoveAll(v.path("d/a"))
			os.MkdirAll(v.path("d"), 0o755)
			rename(t, disk, v.path("d/a"))
			v.sync()
			if v.read("d/a/b.txt") != "edited" || v.exists(ar) || len(v.asides()) != 0 || notes() != 0 {
				t.Fatalf("on disk %v, records %v, told %d times", tree(t, v.path("")), v.asides(), notes())
			}
			if !reader && v.remote("d/a/b.txt") != "edited" {
				t.Fatal("the edit did not upload")
			}
		})
	}
}

// Its folder deleted, an aside is named once and holds up neither the delete nor the rest. Only the
// binding stays, as the folder may have been moved, until the person says that it is gone.
func TestAsideWhoseFolderIsDeleted(t *testing.T) {
	for how := range ending {
		t.Run(how, func(t *testing.T) {
			v := setup(t, map[string]string{"a/b.txt": "server", "top.txt": "top"})
			ar := v.crashAside("a/b.txt")
			if err := os.RemoveAll(v.path("a")); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				v.write("top.txt", "edited")
				v.sync()
			}
			if v.remote("top.txt") != "edited" || slices.Contains(v.r.Paths(t, v.ws), "a/b.txt") {
				t.Fatalf("on the server: %v", v.r.Paths(t, v.ws))
			}
			v.waitsFor(t, how)
			mkdir(t, filepath.Join(v.root, rootGone))
			v.ends(t, how)
			if all, _ := v.e.DB.Bindings(); len(all) != 0 || len(v.asides()) != 0 || !missing(filepath.Join(v.root, rootMark)) || !missing(filepath.Join(v.root, rootGone)) {
				t.Fatalf("bindings %+v, records %v", all, v.asides())
			}
			issues, _ := v.e.DB.Issues()
			if n := len(slices.DeleteFunc(issues, func(i Issue) bool { return !strings.Contains(i.Detail, path.Base(ar)) })); n != 1 {
				t.Fatalf("told %d times", n)
			}
		})
	}
}

// The folder an aside was in, or the whole workspace folder, was deleted and is made again, the
// deletes taken back or confirmed: the record holds up neither, and the file stays named.
func TestAsideWhoseFolderIsMadeAgain(t *testing.T) {
	for _, rel := range []string{"", "a"} {
		for _, allow := range []bool{true, false} {
			t.Run("folder="+rel+", deletes confirmed="+strconv.FormatBool(allow), func(t *testing.T) {
				files := map[string]string{"a/b.txt": "server", "top.txt": "top"}
				for i := range 25 {
					files["a/"+strconv.Itoa(i)+".txt"] = "x"
				}
				v := setup(t, files)
				ar := v.crashAside("a/b.txt")
				if err := os.RemoveAll(v.path(rel)); err != nil {
					t.Fatal(err)
				}
				v.sync()
				if err := v.answer(allow); err != nil {
					t.Fatal(err)
				}
				for i := range 3 {
					v.sync()
					v.write("new.txt", strconv.Itoa(i))
				}
				v.sync()
				if v.remote("new.txt") != "2" {
					t.Fatal("the rest waits")
				}
				if _, left := v.r.Read(t, v.ws, "a/b.txt"); left == allow || v.exists("a/b.txt") == allow {
					t.Fatalf("on the server %v, here %v", left, v.exists("a/b.txt"))
				}
				issues, _ := v.e.DB.Issues()
				if n := len(slices.DeleteFunc(issues, func(i Issue) bool { return !strings.Contains(i.Detail, path.Base(ar)) })); n != 1 {
					t.Fatalf("told %d times", n)
				}
			})
		}
	}
}

// The same with the snapshot that fills the new workspace folder cut short: the next pass goes on,
// and with the old folder back the file still gets its name.
func TestAsideWhileTheWorkspaceFolderIsFilledAgain(t *testing.T) {
	for _, back := range []bool{false, true} {
		t.Run("back="+strconv.FormatBool(back), func(t *testing.T) {
			v := setup(t, map[string]string{"a/b.txt": "server", "top.txt": "top"})
			v.write("a/b.txt", "edited")
			ar := v.crashAside("a/b.txt")
			old := v.root + "-old"
			rename(t, v.path(""), old)
			v.sync()
			id, err := v.e.makeWorkspaceFolder(v.path(""))
			mkdir(t, v.path("a"))
			if err := errors.Join(err, v.e.DB.Set(madeKey(v.ws), id), v.e.recoverAsides(v.binding(), false)); err != nil || len(v.asides()) != 1 {
				t.Fatalf("%v, records %v", err, v.asides())
			}
			if back {
				os.RemoveAll(v.path(""))
				rename(t, old, v.path(""))
				v.sync()
				if v.read("a/b.txt") != "edited" || v.exists(ar) || v.remote("a/b.txt") != "edited" {
					t.Fatalf("on disk %v", tree(t, v.path("")))
				}
				return
			}
			if err := errors.Join(os.Remove(v.path("a")), v.answer(false)); err != nil {
				t.Fatal(err)
			}
			v.sync()
			if v.read("a/b.txt") != "server" || v.read("top.txt") != "top" {
				t.Fatalf("on disk %v", tree(t, v.path("")))
			}
		})
	}
}

// A copy set aside in the folder a snapshot made, before a pass took that for the synced one, has
// its name back like any other.
func TestAsideInAFolderJustMade(t *testing.T) {
	for _, first := range []bool{true, false} { // the workspace's first folder, or one after it
		t.Run("first="+strconv.FormatBool(first), func(t *testing.T) {
			v := setup(t, map[string]string{"a/b.txt": "server"})
			old := "1-1"
			if first {
				old = ""
			}
			if err := v.e.DB.SetConfig(map[string]string{madeKey(v.ws): idAt(v.path("")), folderKey(v.ws): old}); err != nil {
				t.Fatal(err)
			}
			for _, only := range []bool{false, true} {
				ar := v.crashAside("a/b.txt")
				if err := v.e.recoverAsides(v.binding(), only); err != nil || v.exists(ar) || !v.exists("a/b.txt") || len(v.asides()) != 0 {
					t.Fatalf("%v, on disk %v", err, tree(t, v.path("")))
				}
			}
		})
	}
}

// Two copies of one name in a folder that is away are both named.
func TestTwoAsidesWhoseFolderIsAway(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "server"})
	v.crashAside("a/b.txt")
	v.write("a/b.txt", "second")
	v.crashAsideAs("a/b.txt", asidePrefix+"2")
	disk := v.root + "-disk"
	rename(t, v.path("a"), disk)
	for range 2 {
		v.sync()
		if issues, _ := v.e.DB.Issues(); len(issues) != 2 || len(v.asides()) != 2 {
			t.Fatalf("told %+v, records %v", issues, v.asides())
		}
	}
}

// The mark is there while a copy is aside, and gone when the evict ends.
func TestEvictMarksTheRoot(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "a"})
	mark := filepath.Join(v.root, rootMark)
	var id string
	testAfterAside = func() {
		as, _ := v.e.DB.Asides(v.ws)
		for ar := range as {
			id = v.e.DB.asideRoot(v.ws, ar)
			p := v.path(ar)
			if fi, err := os.Lstat(p); err != nil || v.e.DB.asideID(v.ws, ar) != folderID(inode(p, fi), birth(p, fi)) {
				t.Errorf("record names the file %q, %v", v.e.DB.asideID(v.ws, ar), err)
			}
		}
		if id == "" || id != v.rootMark(rootID) {
			t.Errorf("record names %q, root %q", id, v.rootMark(rootID))
		}
	}
	t.Cleanup(func() { testAfterAside = nil })
	if err := v.e.Choose(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if id == "" || !missing(mark) {
		t.Fatalf("id %q; the mark stayed: %v", id, !missing(mark))
	}
}

// A root that cannot be marked does not keep an evict from removing copies.
func TestEvictWithoutAMark(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "a"})
	if err := os.MkdirAll(filepath.Join(v.root, rootMark, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := v.e.Choose(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if v.exists("") {
		t.Fatalf("not removed: %v", tree(t, v.root))
	}
}

// A record without an ID (its root could not be marked) goes by the workspace folder: with it
// the aside is known to be gone, without it every record stays.
func TestAsideWithoutARootID(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "server", "top.txt": "top"})
	if err := v.e.DB.PutAside(v.ws, "a/"+asidePrefix+"1", "a/b.txt", "", ""); err != nil {
		t.Fatal(err)
	}
	back := v.pull(true)
	if err := v.e.Sync(context.Background()); err == nil || !strings.Contains(err.Error(), "disk connected") {
		t.Fatalf("pass without the disk: %v", err)
	}
	if n, err := v.e.DB.asideCount(); err != nil || n != 1 {
		t.Fatalf("%d records, %v", n, err)
	}
	back()
	v.sync()
	if n, err := v.e.DB.asideCount(); err != nil || n != 0 || v.read("a/b.txt") != "server" {
		t.Fatalf("%d records, %v; tree %v", n, err, tree(t, v.root))
	}
}
