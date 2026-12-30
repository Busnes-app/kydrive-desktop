package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-desktop/core/brand"
)

// The record of an aside that moved with its folder goes only once the file is in Unsynced/, and no
// workspace is forgotten before that: under its hidden name nobody would find the edit.
func TestMovedAsideMoveFailureKeepsRecord(t *testing.T) {
	for how, end := range map[string]func(v *env) error{
		"pass":           func(v *env) error { return nil },
		"unchoose":       func(v *env) error { v.e.Choose(context.Background(), nil); return nil }, // it only warns
		"keep the files": func(v *env) error { return v.e.Release() },
		"lost access":    func(v *env) error { return ending["lost access"](t, v) },
	} {
		t.Run(how, func(t *testing.T) {
			v := setup(t, map[string]string{"a/b.txt": "server", "top.txt": "top"})
			v.write("a/b.txt", "edited")
			ar := v.crashAside("a/b.txt")
			rename(t, v.path("a"), v.path("z"))
			blocked := filepath.Join(v.root, Unsynced)
			if err := os.WriteFile(blocked, []byte("a file in the way"), 0o644); err != nil {
				t.Fatal(err)
			}
			v.e.Sync(context.Background())
			if v.asides()[ar] != "a/b.txt" || !v.exists(strings.Replace(ar, "a/", "z/", 1)) {
				t.Fatalf("recorded %v, on disk %v", v.asides(), contents(t, v.root))
			}
			end(v)
			if ws, err := v.e.DB.Bindings(); err != nil || len(ws) != 1 {
				t.Fatalf("the workspace was forgotten: %v, %v, %v", ws, err, contents(t, v.root))
			}
			os.Remove(blocked)
			end(v)
			v.e.Sync(context.Background())
			if got := contents(t, blocked); len(v.asides()) != 0 || len(got) != 1 || !strings.HasSuffix(got[0], "=edited") {
				t.Fatalf("recorded %v, kept %v", v.asides(), got)
			}
			if gone := how == "unchoose" || how == "lost access"; v.exists("top.txt") == gone || gone && !missing(v.path("")) {
				t.Fatalf("on disk %v", contents(t, v.root))
			}
		})
	}
}

// A hidden name in a folder that took the place of a synced one is not one an interrupted removal left
// here: the file stays in it, in a pass and when the workspace goes.
func TestLeftoverInAReplacedFolderStays(t *testing.T) {
	for how, end := range map[string]func(v *env) error{
		"pass":           func(v *env) error { return v.e.Sync(context.Background()) },
		"keep the files": func(v *env) error { return v.e.Release() },
		"lost access":    func(v *env) error { return ending["lost access"](t, v) },
	} {
		for _, rel := range []string{"a", "a/sub"} {
			t.Run(how+", "+rel, func(t *testing.T) {
				v := setup(t, with(fewFiles, "a/sub/4.txt", "4"))
				name := asidePrefix + "7"
				v.swapped(rel, map[string]string{name: "theirs"})
				if err := end(v); err != nil {
					t.Fatal(err)
				}
				if v.read(rel+"/"+name) != "theirs" || !missing(filepath.Join(v.root, Unsynced)) {
					t.Fatalf("on disk %v", contents(t, v.root))
				}
			})
		}
	}
}

// Where the synced folder cannot be told from another, a workspace that goes leaves the files: a core
// up to v0.7.3 recorded no ID for the workspace folder, and on a disk that does not say when a
// folder was made another one can have its number. The person is told, and the workspace is forgotten.
func TestEvictWithoutRecordedFolderIDLeavesReplacement(t *testing.T) {
	real := folderID
	defer func() { folderID = real }()
	for how, end := range ending {
		for name, unknown := range map[string]func(t *testing.T, v *env){
			"no record": func(t *testing.T, v *env) {
				copyTree(t, v.path(""), v.root+"-copy")
				rename(t, v.path(""), v.root+"-disk")
				rename(t, v.root+"-copy", v.path(""))
				if err := errors.Join(v.e.DB.Set(folderKey(v.ws), ""), v.e.DB.Set(madeKey(v.ws), "")); err != nil {
					t.Fatal(err)
				}
			},
			"the number only": func(*testing.T, *env) {},
		} {
			t.Run(how+", "+name, func(t *testing.T) {
				folderID = real
				if name == "the number only" {
					folderID = func(id uint64, _ int64) string { return real(id, 0) }
				}
				v := setup(t, map[string]string{"a/b.txt": "server", "top.txt": "top"})
				v.sync()
				unknown(t, v)
				if err := end(t, v); err != nil {
					t.Fatal(err)
				}
				if v.read("top.txt") != "top" || v.read("a/b.txt") != "server" {
					t.Fatalf("on disk %v", contents(t, v.root))
				}
				if all, err := v.e.DB.Bindings(); err != nil || len(all) != 0 {
					t.Fatalf("still bound: %+v, %v", all, err)
				}
				if v.told("so the files in it were left on this "+brand.Device) != 1 || v.told("Its synced files were removed") != 0 {
					t.Error("the person was not told, or told that the files went")
				}
			})
		}
	}
}

// Ordinary syncing does not ask for a certain ID: what is deleted on the server goes here too.
func TestServerDeletesOnADiskWithoutCertainIDs(t *testing.T) {
	real := folderID
	defer func() { folderID = real }()
	folderID = func(id uint64, _ int64) string { return real(id, 0) }
	v := setup(t, map[string]string{"a/b.txt": "server", "c/d.txt": "d", "top.txt": "top"})
	v.sync()
	v.r.Remove(t, v.ws, "a/b.txt")
	v.r.Remove(t, v.ws, "c")
	v.sync()
	if v.exists("a/b.txt") || v.exists("c") || v.read("top.txt") != "top" {
		t.Fatalf("on disk %v", contents(t, v.root))
	}
}

// What is in another folder than the synced one is not the workspace's, a hidden file of its own too.
func TestForgetLeavesHiddenFilesInAnotherFolder(t *testing.T) {
	v := setup(t, map[string]string{"top.txt": "top"})
	rename(t, v.path(""), v.root+"-disk")
	mkdir(t, v.path(""))
	v.write(asidePrefix+"7", "another one's")
	if err := v.e.Release(); err != nil {
		t.Fatal(err)
	}
	if got := contents(t, v.root); len(got) != 1 || got[0] != "Docs/"+asidePrefix+"7=another one's" {
		t.Fatalf("on disk %v", got)
	}
}

// Another folder takes the workspace folder's place before it is looked through for hidden files, or
// once it is open for that: a file of that kind in the other is not touched, and one in the synced
// folder that was open is kept.
func TestForgetLooksOnlyInTheSyncedFolder(t *testing.T) {
	for _, when := range []string{"before", "open"} {
		t.Run(when, func(t *testing.T) {
			if when == "open" && runtime.GOOS == "windows" {
				t.Skip("Windows keeps an open folder in its place")
			}
			v := setup(t, map[string]string{"a/b.txt": "b"})
			v.write("a/"+asidePrefix+"7", "an edit")
			disk := v.root + "-disk"
			swap := func() {
				testBeforeLeftovers = nil
				rename(t, v.path(""), disk)
				v.write("a/"+asidePrefix+"7", "another one's")
			}
			here, there := []string{"Docs/a/" + asidePrefix + "7=another one's"}, []string{"a/" + asidePrefix + "7=an edit", "a/b.txt=b"}
			if when == "open" {
				testBeforeLeftovers = swap
				defer func() { testBeforeLeftovers = nil }()
				here, there = append(here, "Unsynced/Docs/a/recovered-1.txt=an edit"), there[1:]
			} else {
				swap()
			}
			if err := v.e.Release(); err != nil {
				t.Fatal(err)
			}
			if got := contents(t, v.root); !slices.Equal(got, here) {
				t.Fatalf("on disk %v", got)
			}
			if got := contents(t, disk); !slices.Equal(got, there) {
				t.Fatalf("in the synced folder %v", got)
			}
		})
	}
}
