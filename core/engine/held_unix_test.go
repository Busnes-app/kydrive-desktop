//go:build !windows

package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// heldAside is a workspace on a disk without a safe move whose a/b.txt, edited, a crash left
// aside at ar.
func heldAside(t *testing.T) (v *env, ar string) {
	v = setup(t, map[string]string{"a/b.txt": "server", "a/c.txt": "c", "top.txt": "top"})
	moving(t, false, nil, nil)
	v.write("a/b.txt", "edited")
	return v, v.crashAside("a/b.txt")
}

// isHeld fails unless the aside keeps its name and bytes, never reached the server, and is
// listed once as waiting under its real name, saying where it is and what both names are.
func (v *env) isHeld(ar, content string) {
	v.t.Helper()
	if v.read(ar) != content || v.unrecovered() != 1 || v.serverHasAside() {
		v.t.Fatalf("aside %q, %d records; tree %v, server %v", v.read(ar), v.unrecovered(), tree(v.t, v.root), v.r.Paths(v.t, v.ws))
	}
	issues, err := v.e.DB.Issues()
	if err != nil {
		v.t.Fatal(err)
	}
	issues = slices.DeleteFunc(issues, func(i Issue) bool { return i.Kind != "waiting" })
	if len(issues) != 1 || issues[0].Path != "a/b.txt" {
		v.t.Fatalf("waiting: %+v", issues)
	}
	for _, s := range []string{filepath.Dir(v.path(ar)), "b.txt", filepath.Base(ar), "show hidden files"} {
		if !strings.Contains(issues[0].Detail, s) {
			v.t.Fatalf("%q does not say %q", issues[0].Detail, s)
		}
	}
}

// rename renames as a person does.
func (v *env) rename(from, to string) {
	v.t.Helper()
	if err := os.Rename(v.path(from), v.path(to)); err != nil {
		v.t.Fatal(err)
	}
}

func (v *env) settled() {
	v.t.Helper()
	if v.unrecovered() != 0 || len(v.waiting()) != 0 {
		v.t.Fatalf("%d records, waiting %v", v.unrecovered(), v.waiting())
	}
}

// An aside that cannot go back stays whole, listed, across passes and restarts. It is no local
// delete and the rest of the workspace syncs. Renamed back by the person, it is their edit.
func TestHeldAsideWaits(t *testing.T) {
	v, ar := heldAside(t)
	for _, other := range []string{"first", "second", "third"} {
		v.write("a/c.txt", other)
		v.sync()
		v.isHeld(ar, "edited")
		if v.exists("a/b.txt") || v.remote("a/b.txt") != "server" || v.remote("a/c.txt") != other {
			t.Fatalf("tree %v, server %v", tree(t, v.path("")), v.r.Paths(t, v.ws))
		}
		v.reopen()
	}
	v.rename(ar, "a/b.txt")
	v.sync()
	v.settled()
	if v.read("a/b.txt") != "edited" || v.remote("a/b.txt") != "edited" {
		t.Fatalf("here %q, server %q", v.read("a/b.txt"), v.remote("a/b.txt"))
	}
}

// The server's newer version arrives under the real name; the aside stays beside it, and the
// list then says that there are two.
func TestHeldAsideBesideANewerVersion(t *testing.T) {
	for name, keep := range map[string]bool{"keep both": true, "delete": false} {
		t.Run(name, func(t *testing.T) {
			v, ar := heldAside(t)
			v.sync()
			v.r.Put(t, v.ws, "a/b.txt", []byte("newer"))
			for range 2 {
				v.sync()
				v.isHeld(ar, "edited")
				if v.read("a/b.txt") != "newer" || v.remote("a/b.txt") != "newer" {
					t.Fatalf("here %q, server %q", v.read("a/b.txt"), v.remote("a/b.txt"))
				}
				if held, err := v.e.held(Workspace{ID: v.ws, Dir: "Docs"}); err != nil || !strings.Contains(held["a/b.txt"], "second copy") {
					t.Fatalf("%v %v", held, err)
				}
				v.reopen()
			}
			// What is saved under the real name meanwhile is an ordinary file.
			v.write("a/b.txt", "newer, edited here")
			v.sync()
			v.isHeld(ar, "edited")
			if v.remote("a/b.txt") != "newer, edited here" {
				t.Fatalf("server %q", v.remote("a/b.txt"))
			}
			want := []string{"a/b.txt", "a/c.txt", "top.txt"}
			if keep {
				v.rename(ar, "a/mine.txt")
				want = []string{"a/b.txt", "a/c.txt", "a/mine.txt", "top.txt"}
			} else if err := os.Remove(v.path(ar)); err != nil {
				t.Fatal(err)
			}
			v.sync()
			v.settled()
			got := v.r.Paths(t, v.ws)
			slices.Sort(got)
			if !slices.Equal(got, want) || keep && v.remote("a/mine.txt") != "edited" {
				t.Fatalf("server %v, want %v", got, want)
			}
		})
	}
}

// Whatever the server does to the file or its folder, the aside stays with its record, and
// renamed back it is the person's edit.
func TestHeldAsideAndAServerChange(t *testing.T) {
	for name, c := range map[string]struct {
		change      func(v *env)
		there, back []string // on the server, while it waits and once renamed back
		at          string   // where the edit is in the end
	}{
		"file removed": {func(v *env) { v.r.Remove(v.t, v.ws, "a/b.txt") },
			[]string{"a/c.txt", "top.txt"}, []string{"a/b.txt", "a/c.txt", "top.txt"}, "a/b.txt"},
		"file renamed": {func(v *env) { v.r.Rename(v.t, v.ws, "a/b.txt", "new.txt") },
			[]string{"a/c.txt", "a/new.txt", "top.txt"}, []string{"a/b.txt", "a/c.txt", "a/new.txt", "top.txt"}, "a/b.txt"},
		"folder renamed": {func(v *env) { v.r.Rename(v.t, v.ws, "a", "z") },
			[]string{"top.txt", "z/b.txt", "z/c.txt"}, []string{"top.txt", "z/b.txt", "z/c.txt"}, "z/b.txt"},
	} {
		t.Run(name, func(t *testing.T) {
			v, ar := heldAside(t)
			v.sync()
			c.change(v)
			server := func() []string { p := v.r.Paths(t, v.ws); slices.Sort(p); return p }
			for range 2 {
				v.sync()
				v.isHeld(ar, "edited")
				if !slices.Equal(server(), c.there) {
					t.Fatalf("server %v, want %v", server(), c.there)
				}
				v.reopen()
			}
			v.rename(ar, "a/b.txt")
			v.sync()
			v.sync() // a folder that waited moves in the first
			v.settled()
			if !slices.Equal(server(), c.back) || v.read(c.at) != "edited" || v.remote(c.at) != "edited" {
				t.Fatalf("server %v, want %v; tree %v", server(), c.back, tree(t, v.path("")))
			}
		})
	}
}

// The server removes the folder and a program writes to a copy right after it moved aside: the
// copy waits from that very pass on, and the folder does not come back on the server.
func TestHeldAsideInARemovedFolder(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "server", "top.txt": "top"})
	v.editAside("a", "edited meanwhile")
	folder := func() string {
		it, err := v.e.DB.ItemAt(v.ws, "a")
		if err != nil || it == nil {
			t.Fatalf("the folder has no record: %v", err)
		}
		return it.ID
	}
	id := folder()
	func() {
		moving(t, false, nil, nil)
		v.r.Remove(t, v.ws, "a/b.txt")
		v.r.Remove(t, v.ws, "a")
		for range 2 {
			v.sync()
			as, err := v.e.DB.Asides(v.ws)
			if err != nil || len(as) != 1 {
				t.Fatalf("asides %v %v", as, err)
			}
			for ar := range as {
				v.isHeld(ar, "edited meanwhile")
			}
			if got := v.r.Paths(t, v.ws); !slices.Equal(got, []string{"top.txt"}) {
				t.Fatalf("server %v", got)
			}
			if folder() != id {
				t.Fatal("the folder was added to the server again")
			}
			v.reopen()
		}
	}()
	renameExcl = renameNoReplace // the folder is on a disk that can
	v.sync()
	v.sync()
	v.settled()
	if v.kept("a/b.txt") != "edited meanwhile" && v.read("a/b.txt") != "edited meanwhile" {
		t.Fatalf("tree %v", tree(t, v.root))
	}
}

// However a binding ends, it stays while an aside waits, and the error says what to do,
// with or without files in which macOS keeps the attributes of the aside and its folder.
func TestHeldAsideKeepsItsBinding(t *testing.T) {
	for _, end := range asideEnds {
		for _, tagged := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s tagged=%v", end.name, tagged), func(t *testing.T) {
				v, ar := heldAside(t)
				if tagged {
					onMac(t, true)
					v.write("._a", double)
					v.write("a/._"+filepath.Base(ar), double)
				}
				err := end.begin(v)
				for range 2 {
					if err == nil {
						t.Fatal("passed with an aside waiting")
					}
					for _, s := range []string{v.path("a"), "b.txt", filepath.Base(ar)} {
						if !strings.Contains(err.Error(), s) {
							t.Fatalf("%v does not say %q", err, s)
						}
					}
					if v.read(ar) != "edited" || v.unrecovered() != 1 || !v.bound() || v.exists("top.txt") != end.keepsFiles {
						t.Fatalf("%d records, bound %v, tree %v", v.unrecovered(), v.bound(), tree(t, v.root))
					}
					v.reopen()
					err = end.again(v)
				}
				v.rename(ar, "a/b.txt")
				if tagged { // macOS, with it
					v.rename("a/._"+filepath.Base(ar), "a/._b.txt")
				}
				// An edited file belongs in Unsynced/ where it can move; an unlink leaves it.
				renameExcl = renameNoReplace
				if err := end.again(v); err != nil {
					t.Fatal(err)
				}
				b, err := os.ReadFile(filepath.Join(v.root, Unsynced, "Docs", "a", "b.txt"))
				if end.keepsFiles {
					b, err = os.ReadFile(v.path("a/b.txt"))
				}
				if err != nil || string(b) != "edited" || v.bound() || v.unrecovered() != 0 {
					t.Fatalf("%q %v, bound %v, tree %v", b, err, v.bound(), tree(t, v.root))
				}
			})
		}
	}
}

// A reader's aside is listed too; the server's version comes back beside it.
func TestHeldAsideInAReaderWorkspace(t *testing.T) {
	v, ar := heldAside(t)
	v.frontLists(nil, func(list []map[string]any) []map[string]any {
		for _, w := range list {
			w["role"] = "reader"
		}
		return list
	})
	for range 3 {
		if err := v.e.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
		v.isHeld(ar, "edited")
	}
	if v.read("a/b.txt") != "server" || v.remote("a/b.txt") != "server" {
		t.Fatalf("tree %v", tree(t, v.path("")))
	}
}

// Moved by hand with its folder, an aside has no record there. The workspace then sends
// nothing, and its error names the file, until the person gives it its name.
func TestHeldAsideInAFolderMovedByHand(t *testing.T) {
	v, ar := heldAside(t)
	v.sync()
	v.rename("a", "z")
	for range 2 {
		if err := v.e.Sync(context.Background()); err == nil || !strings.Contains(err.Error(), v.path("z/"+filepath.Base(ar))) {
			t.Fatalf("error %v, want the file named", err)
		}
		if v.remote("a/b.txt") != "server" || v.serverHasAside() || v.read("z/"+filepath.Base(ar)) != "edited" {
			t.Fatalf("tree %v, server %v", tree(t, v.path("")), v.r.Paths(t, v.ws))
		}
		v.reopen()
	}
	v.rename("z/"+filepath.Base(ar), "z/b.txt")
	v.sync()
	v.settled()
	if v.remote("z/b.txt") != "edited" || v.remote("z/c.txt") != "c" {
		t.Fatalf("server %v", v.r.Paths(t, v.ws))
	}
}

// A copy of its folder does not take the record from an aside that is still in its place.
func TestHeldAsideInACopiedFolder(t *testing.T) {
	v, ar := heldAside(t)
	copyTree(t, v.path("a"), v.path("z"))
	if err := v.e.Sync(context.Background()); err == nil || !strings.Contains(err.Error(), v.path("z/"+filepath.Base(ar))) {
		t.Fatalf("error %v, want the copy named", err)
	}
	if v.asides()[ar] != "a/b.txt" {
		t.Fatalf("records %v", v.asides())
	}
}

// Two copies of one name are both named, without and with a file at the real path; settled one
// by one, the list follows.
func TestTwoHeldAsidesOfOneName(t *testing.T) {
	v, one := heldAside(t)
	v.write("a/b.txt", "edited again")
	two := v.crashAsideAs("a/b.txt", asidePrefix+"2")
	both := []string{filepath.Base(one), filepath.Base(two)}
	says := func(want ...string) {
		t.Helper()
		v.sync()
		issues, err := v.e.DB.Issues()
		if err != nil {
			t.Fatal(err)
		}
		issues = slices.DeleteFunc(issues, func(i Issue) bool { return i.Kind != "waiting" })
		if len(issues) != 1 || issues[0].Path != "a/b.txt" {
			t.Fatalf("waiting: %+v", issues)
		}
		for _, s := range append(want, filepath.Dir(v.path(one))) {
			if !strings.Contains(issues[0].Detail, s) {
				t.Fatalf("%q does not say %q", issues[0].Detail, s)
			}
		}
	}
	says(append(both, "holds 2 copies of b.txt")...)
	if v.remote("a/b.txt") != "server" || v.serverHasAside() || v.read(one) != "edited" || v.read(two) != "edited again" {
		t.Fatalf("tree %v, server %v", tree(t, v.path("")), v.r.Paths(t, v.ws))
	}
	v.r.Put(t, v.ws, "a/b.txt", []byte("newer"))
	v.sync()
	says(append(both, "2 more copies of b.txt")...)
	v.rename(one, "a/mine.txt")
	says(filepath.Base(two), "a second copy of b.txt")
	if v.rootMark(rootID) == "" {
		t.Fatal("the root lost its mark while an aside is recorded")
	}
	v.rename(two, "a/mine too.txt")
	v.sync()
	v.settled()
	if v.rootMark(rootID) != "" {
		t.Fatal("the mark stayed after the last aside")
	}
	if v.remote("a/mine.txt") != "edited" || v.remote("a/mine too.txt") != "edited again" || v.remote("a/b.txt") != "newer" {
		t.Fatalf("server %v", v.r.Paths(t, v.ws))
	}
}
