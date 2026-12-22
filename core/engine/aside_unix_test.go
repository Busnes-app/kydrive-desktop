//go:build !windows

package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// asideEnds are the four ways a binding ends. begin starts one and returns its error (or the
// next pass's), again is what a later pass or call does.
var asideEnds = []struct {
	name         string
	keepsFiles   bool
	begin, again func(v *env) error
}{
	{"unchoose", false, func(v *env) error {
		if err := v.e.Choose(context.Background(), nil); err != nil {
			v.t.Fatal(err)
		}
		return v.e.Sync(context.Background())
	}, func(v *env) error { return v.e.Sync(context.Background()) }},
	{"lost access", false, func(v *env) error {
		v.counting()
		v.r.DropAccess(v.t, v.ws)
		v.passes(LostAfter + 2*lostSpread) // past the bound: decided with every fact
		return v.e.Sync(context.Background())
	}, func(v *env) error { return v.e.Sync(context.Background()) }},
	{"unlink keeping files", true, func(v *env) error { return v.e.StartRelease() }, func(v *env) error { return v.e.ResumeRelease() }},
	{"wipe", false, func(v *env) error { return v.e.StartWipe() }, func(v *env) error { return v.e.ResumeWipe() }},
}

// linkedAside is a workspace whose folder a, or the whole workspace folder (rel ""), holds a
// crashed aside with an edit and was moved elsewhere, a link left in its place.
func linkedAside(t *testing.T, rel string) (v *env, away string) {
	v = setup(t, map[string]string{"a/b.txt": "server", "top.txt": "top"})
	ar := v.crashAside("a/b.txt")
	if err := os.WriteFile(v.path(ar), []byte("edited before the crash"), 0o644); err != nil {
		t.Fatal(err)
	}
	away = filepath.Join(t.TempDir(), "moved")
	if err := os.Rename(v.path(rel), away); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(away, v.path(rel)); err != nil {
		t.Fatal(err)
	}
	return v, away
}

func (v *env) unrecovered() int {
	v.t.Helper()
	as, err := v.e.DB.Asides(v.ws)
	if err != nil {
		v.t.Fatal(err)
	}
	return len(as)
}

func (v *env) bound() bool {
	v.t.Helper()
	all, err := v.e.DB.Bindings()
	if err != nil {
		v.t.Fatal(err)
	}
	return len(all) != 0
}

// A binding never goes while an aside's folder is linked away: record, link and binding stay
// through every retry, the error says what to do, and the file is recovered once it is back.
func TestAsideUnderALinkKeepsItsBinding(t *testing.T) {
	for _, rel := range []string{"a", ""} {
		for _, end := range asideEnds {
			t.Run(end.name+" "+rel, func(t *testing.T) {
				v, away := linkedAside(t, rel)
				err := end.begin(v)
				for range 2 {
					if err == nil || !strings.Contains(err.Error(), "link") {
						t.Fatalf("error %v, want what to do about the link", err)
					}
					if v.unrecovered() != 1 || !v.bound() {
						t.Fatalf("%d records, bound %v", v.unrecovered(), v.bound())
					}
					if fi, err := os.Lstat(v.path(rel)); err != nil || fi.Mode()&os.ModeSymlink == 0 {
						t.Fatalf("the link went: %v %v", fi, err)
					}
					err = end.again(v)
				}
				if rel == "a" && v.exists("top.txt") != end.keepsFiles {
					t.Fatalf("top.txt there: %v", v.exists("top.txt"))
				}
				moveBack(t, v, rel, away)
				if err := end.again(v); err != nil {
					t.Fatal(err)
				}
				at := filepath.Join(v.root, Unsynced, "Docs", "a", "b.txt")
				if end.keepsFiles {
					at = v.path("a/b.txt")
				}
				if b, err := os.ReadFile(at); err != nil || string(b) != "edited before the crash" {
					t.Fatalf("not recovered: %q %v; tree %v", b, err, tree(t, v.root))
				}
				if v.unrecovered() != 0 || v.bound() {
					t.Fatalf("%d records, bound %v", v.unrecovered(), v.bound())
				}
			})
		}
	}
}

// A folder that never comes back: deleting the link gives it up. The binding goes, and an
// issue still says which file the aside in the moved folder is.
func TestAsideGivenUpByDeletingTheLink(t *testing.T) {
	for _, end := range asideEnds {
		t.Run(end.name, func(t *testing.T) {
			v, away := linkedAside(t, "a")
			if err := end.begin(v); err == nil {
				t.Fatal("passed with the aside unrecovered")
			}
			if err := os.Remove(v.path("a")); err != nil {
				t.Fatal(err)
			}
			if err := end.again(v); err != nil {
				t.Fatal(err)
			}
			if v.unrecovered() != 0 || v.bound() {
				t.Fatalf("%d records, bound %v", v.unrecovered(), v.bound())
			}
			if b, err := os.ReadFile(filepath.Join(away, asidePrefix+"1")); err != nil || string(b) != "edited before the crash" {
				t.Fatalf("the moved folder changed: %q %v", b, err)
			}
			issues, err := v.e.DB.Issues()
			if err != nil {
				t.Fatal(err)
			}
			var told int
			for _, i := range issues {
				if i.Path == "Docs/a/b.txt" && strings.Contains(i.Detail, asidePrefix+"1") {
					told++
				}
			}
			if told != 1 {
				t.Fatalf("told %d times: %+v", told, issues)
			}
		})
	}
}

// Something else standing at the aside's name is not the copy: it holds the binding until it
// is moved away.
func TestAsideNameTakenByALink(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "server"})
	ar := v.crashAside("a/b.txt")
	elsewhere := filepath.Join(t.TempDir(), "b.txt")
	if err := os.Rename(v.path(ar), elsewhere); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, v.path(ar)); err != nil {
		t.Fatal(err)
	}
	if err := v.e.StartRelease(); err == nil || !strings.Contains(err.Error(), ar) {
		t.Fatalf("error %v, want %s named", err, ar)
	}
	if v.unrecovered() != 1 || !v.bound() {
		t.Fatal("the record or binding went")
	}
	if err := os.Remove(v.path(ar)); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(elsewhere, v.path(ar)); err != nil {
		t.Fatal(err)
	}
	if err := v.e.ResumeRelease(); err != nil {
		t.Fatal(err)
	}
	if v.read("a/b.txt") != "server" || v.bound() {
		t.Fatalf("tree %v", tree(t, v.path("")))
	}
}

// A file that can be linked but not removed where it is (a read-only folder) stays there alone:
// tries that fail leave no copies behind, and the one that works makes one. An unconfirmed lost
// access deletes nothing, so it moves straight to Unsynced/.
func TestFailedMoveLeavesNoCopy(t *testing.T) {
	for _, excl := range []bool{true, false} {
		t.Run(fmt.Sprintf("exclusive rename=%v", excl), func(t *testing.T) {
			lacking(t, excl, true, func(string) {})
			v := setup(t, map[string]string{"d/x.txt": "x"})
			readOnly(t, v.path("d"))
			w, err := v.e.workspace(v.ws)
			if err != nil {
				t.Fatal(err)
			}
			for range 3 {
				if err := v.e.evict(w, "d", deleteFacts{Cause: causeLost}); err == nil {
					t.Fatal("the file moved out of a read-only folder")
				}
			}
			if left, _ := os.ReadDir(filepath.Join(v.root, Unsynced, "Docs", "d")); len(left) != 0 || v.read("d/x.txt") != "x" {
				t.Fatalf("failed moves left %v", left)
			}
			if err := os.Chmod(v.path("d"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := v.e.evict(w, "d", deleteFacts{Cause: causeLost}); err != nil {
				t.Fatal(err)
			}
			if left, _ := os.ReadDir(filepath.Join(v.root, Unsynced, "Docs", "d")); len(left) != 1 || v.kept("d/x.txt") != "x" || v.exists("d/x.txt") {
				t.Fatalf("after the move: %v", left)
			}
		})
	}
}

// A link moves as a link: a hard link would make its target the thing kept.
func TestRenameNewMovesALinkItself(t *testing.T) {
	dir := t.TempDir()
	target, src, dst := filepath.Join(dir, "target"), filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	os.WriteFile(target, []byte("x"), 0o644)
	if err := os.Symlink(target, src); err != nil {
		t.Fatal(err)
	}
	if err := renameNew(src, dst); err != nil {
		t.Fatal(err)
	}
	if to, err := os.Readlink(dst); err != nil || to != target || !missing(src) {
		t.Fatalf("dst links to %q: %v", to, err)
	}
}

// lacking makes the file system one without the exclusive rename and, unless links work, without
// hard links. race runs right before each call that could move something to dst.
func lacking(t *testing.T, excl, links bool, race func(dst string)) {
	t.Helper()
	oldExcl, oldLink := renameExcl, hardLink
	t.Cleanup(func() { renameExcl, hardLink = oldExcl, oldLink })
	renameExcl = func(src, dst string) error {
		race(dst)
		if !excl {
			return syscall.EINVAL
		}
		return oldExcl(src, dst)
	}
	hardLink = func(src, dst string) error {
		race(dst)
		if !links {
			return &os.LinkError{Op: "link", Old: src, New: dst, Err: syscall.EPERM}
		}
		return oldLink(src, dst)
	}
}

// A file saved at the destination at the last moment survives beside the one being moved,
// whatever the file system lacks and whatever is moved; with nothing in the way, what cannot be
// moved safely stays.
func TestRenameNewRacingASave(t *testing.T) {
	for _, fsys := range []struct {
		name        string
		excl, links bool
	}{{"exclusive rename", true, false}, {"links only", false, true}, {"neither", false, false}} {
		for _, kind := range []string{"file", "symlink", "fifo"} {
			for _, race := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/race=%v", fsys.name, kind, race), func(t *testing.T) {
					dir := t.TempDir()
					src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
					var err error
					switch kind {
					case "file":
						err = os.WriteFile(src, []byte("src"), 0o644)
					case "symlink":
						err = os.Symlink("elsewhere", src)
					case "fifo":
						err = syscall.Mkfifo(src, 0o644)
					}
					if err != nil {
						t.Fatal(err)
					}
					before, err := os.Lstat(src)
					if err != nil {
						t.Fatal(err)
					}
					lacking(t, fsys.excl, fsys.links, func(dst string) {
						if race {
							os.WriteFile(dst, []byte("saved just now"), 0o644)
						}
					})
					err = renameNew(src, dst)
					at := src
					switch moves := fsys.excl || fsys.links && kind == "file"; {
					case moves && !race:
						if at = dst; err != nil || !missing(src) {
							t.Fatalf("not moved: %v", err)
						}
					case moves:
						if !errors.Is(err, fs.ErrExist) {
							t.Fatalf("error %v, want ErrExist", err)
						}
					case err == nil || !race && !missing(dst) || !errors.Is(err, fs.ErrExist) && !strings.Contains(err.Error(), src):
						t.Fatalf("moved, or an error that does not name the file: %v", err)
					}
					if after, err := os.Lstat(at); err != nil || !os.SameFile(before, after) {
						t.Fatalf("the moved thing is gone: %v", err)
					}
					if race {
						if b, err := os.ReadFile(dst); err != nil || string(b) != "saved just now" {
							t.Fatalf("the saved file: %q %v", b, err)
						}
					}
				})
			}
		}
	}
}

// Without a safe move an evict keeps what it cannot move where it is, with an error naming it,
// and one that comes later takes it to Unsynced/.
func TestEvictWithoutASafeMoveWaits(t *testing.T) {
	v := setup(t, map[string]string{"d/x.txt": "x", "d/y.txt": "y"})
	w, err := v.e.workspace(v.ws)
	if err != nil {
		t.Fatal(err)
	}
	v.write("d/x.txt", "edited")
	t.Run("lacking", func(t *testing.T) {
		lacking(t, false, false, func(string) {})
		// y is edited after it moved aside, so it is neither deleted nor put back.
		v.editAside("d", "edited meanwhile")
		if err := v.e.evict(w, "d", deleteFacts{Cause: causeUnchoose}); err == nil || !strings.Contains(err.Error(), "d/x.txt") || !strings.Contains(err.Error(), "y.txt") {
			t.Fatalf("error %v, want both files named", err)
		}
		if v.read("d/x.txt") != "edited" || v.unrecovered() != 1 {
			t.Fatalf("tree %v", tree(t, v.path("")))
		}
	})
	if err := v.e.evict(w, "d", deleteFacts{Cause: causeUnchoose}); err != nil {
		t.Fatal(err)
	}
	if v.kept("d/x.txt") != "edited" || v.kept("d/y.txt") != "edited meanwhile" || v.exists("d") || v.unrecovered() != 0 {
		t.Fatalf("tree %v", tree(t, v.path("")))
	}
}

// A workspace leaving after lost access stays that across a restart: a retry, which has no
// facts but the cause, deletes no synced copy. Only an unchoose may, and only where it was one.
func TestLeavingKeepsItsCauseAcrossARestart(t *testing.T) {
	for _, c := range []struct {
		end   int
		cause deleteCause
	}{{0, causeUnchoose}, {1, causeLost}} {
		end := asideEnds[c.end]
		t.Run(end.name, func(t *testing.T) {
			v, away := linkedAside(t, "a")
			top, err := v.e.DB.ItemAt(v.ws, "top.txt")
			if err != nil || top == nil {
				t.Fatal(top, err)
			}
			if err := end.begin(v); err == nil {
				t.Fatal("passed with the aside unrecovered")
			}
			if v.exists("top.txt") {
				t.Fatal("the first removal, with every fact, kept a synced copy")
			}
			for range 2 {
				v.restart()
				if got := v.e.DB.leavingCause(v.ws); got != c.cause {
					t.Fatalf("cause %d after a restart, want %d", got, c.cause)
				}
				// A synced copy with its record, as a removal that stopped part way leaves one.
				v.write("top.txt", "top")
				if err := v.e.DB.PutItem(*top); err != nil {
					t.Fatal(err)
				}
				if err := end.again(v); err == nil {
					t.Fatal("a retry passed with the aside unrecovered")
				}
				if v.exists("top.txt") {
					t.Fatal("the retry left the copy")
				}
				b, err := os.ReadFile(filepath.Join(v.root, Unsynced, "Docs", "top.txt"))
				if kept := err == nil && string(b) == "top"; kept != (c.cause == causeLost) {
					t.Fatalf("kept in Unsynced/: %v (%q %v)", kept, b, err)
				}
			}
			moveBack(t, v, "a", away)
			if err := end.again(v); err != nil {
				t.Fatal(err)
			}
			if b, err := os.ReadFile(filepath.Join(v.root, Unsynced, "Docs", "a", "b.txt")); err != nil || string(b) != "edited before the crash" || v.bound() {
				t.Fatalf("not recovered: %q %v, bound %v", b, err, v.bound())
			}
		})
	}
}

// A record naming no known cause (another version's) deletes nothing.
func TestLeavingForAnUnknownCauseDeletesNothing(t *testing.T) {
	v := setup(t, map[string]string{"top.txt": "top"})
	if err := v.e.DB.Set(leavingKey(v.ws), "1"); err != nil {
		t.Fatal(err)
	}
	v.sync()
	if b, err := os.ReadFile(filepath.Join(v.root, Unsynced, "Docs", "top.txt")); err != nil || string(b) != "top" || v.bound() {
		t.Fatalf("kept: %q %v, bound %v", b, err, v.bound())
	}
}

// Chosen again once access is back, a workspace that was leaving after lost access syncs
// afresh: the finished count does not follow it.
func TestLostAndLeavingChosenAgain(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a/b.txt": "server", "top.txt": "top"})
	v.crashAside("a/b.txt")
	away := linkAway(t, v, "a")
	if err := asideEnds[1].begin(v); err == nil {
		t.Fatal("passed with the aside unrecovered")
	}
	f.mu.Lock()
	f.access[v.ws] = true
	f.mu.Unlock()
	if err := v.e.Choose(context.Background(), []string{v.ws}); err != nil {
		t.Fatal(err)
	}
	if v.marked() || !v.chosen() {
		t.Fatalf("marked %v, chosen %v", v.marked(), v.chosen())
	}
	moveBack(t, v, "a", away)
	v.sync()
	if v.read("top.txt") != "top" || v.read("a/b.txt") != "server" || v.unrecovered() != 0 {
		t.Fatalf("tree %v", tree(t, v.path("")))
	}
}
