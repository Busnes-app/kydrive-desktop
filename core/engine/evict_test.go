package engine

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"runtime"
	"slices"
	"testing"
)

// ending are the ways a whole workspace goes without an order of the server's.
var ending = map[string]func(t *testing.T, v *env) error{
	"unchoose": func(_ *testing.T, v *env) error { return v.e.Choose(context.Background(), nil) },
	"lost access": func(_ *testing.T, v *env) error {
		return v.e.lose(v.binding(), deleteFacts{Cause: causeLost, First: listAbsent, Second: listAbsent, Probe: probeRefused, Identity: identitySame, Counted: true})
	},
}

// Another folder has the place of the workspace folder, or of one in it, when the workspace goes:
// it is left as it is, whatever is in it, and the workspace is forgotten.
func TestEvictLeavesAnotherFolder(t *testing.T) {
	for how, end := range ending {
		t.Run(how+", the workspace folder", func(t *testing.T) {
			v := setup(t, fewFiles)
			disk := v.path("") + "-synced"
			rename(t, v.path(""), disk)
			copyTree(t, disk, v.path(""))
			v.write("mine.txt", "mine")
			before := contents(t, v.path(""))
			if err := end(t, v); err != nil {
				t.Fatal(err)
			}
			if got := contents(t, v.path("")); !slices.Equal(got, before) {
				t.Fatalf("in the other folder: %v, want %v", got, before)
			}
			if all, _ := v.e.DB.Bindings(); len(all) != 0 || v.told("was left as it is") != 1 {
				t.Fatalf("still bound: %+v, told %d times", all, v.told("was left as it is"))
			}
		})
		t.Run(how+", a folder in it", func(t *testing.T) {
			v := setup(t, fewFiles)
			disk := v.swapped("a", map[string]string{"1.txt": "1", "mine.txt": "mine"})
			before := len(contents(t, disk))
			if err := end(t, v); err != nil {
				t.Fatal(err)
			}
			if got := contents(t, v.root); !slices.Equal(got, []string{"Docs/a/1.txt=1", "Docs/a/mine.txt=mine"}) || len(contents(t, disk)) != before {
				t.Fatalf("on disk %v, the synced one %v", got, contents(t, disk))
			}
			if all, _ := v.e.DB.Bindings(); len(all) != 0 || v.told("was left as it is") != 1 {
				t.Fatalf("still bound: %+v, told %d times", all, v.told("was left as it is"))
			}
		})
	}
}

// The sync folder is away when the workspace goes: the workspace stays on record until its disk
// is back, and goes then. One that was deleted here, so that it can be made again, is not waited for.
func TestEvictWaitsForTheSyncFolder(t *testing.T) {
	for how, end := range ending {
		for _, back := range []bool{true, false} {
			t.Run(how+map[bool]string{true: ", back", false: ", deleted"}[back], func(t *testing.T) {
				v := setup(t, fewFiles)
				v.write("a/2.txt", "edited") // not uploaded yet
				disk := v.root + "-disk"
				rename(t, v.root, disk)
				if back {
					makeRoot = func(string, fs.FileMode) error { return fs.ErrPermission }
					defer func() { makeRoot = os.MkdirAll }()
					for range 2 {
						err := end(t, v)
						if how != "unchoose" && !errors.Is(err, errNoRoot) || how == "unchoose" && err != nil {
							t.Fatal(err)
						}
						if all, _ := v.e.DB.Bindings(); len(all) != 1 || !missing(v.root) {
							t.Fatalf("bindings %+v, sync folder gone %v", all, missing(v.root))
						}
						reopen(t, v)
					}
					if how == "unchoose" {
						if err := v.e.Sync(context.Background()); !errors.Is(err, errNoRoot) {
							t.Fatalf("a pass without the disk: %v", err)
						}
					}
					rename(t, disk, v.root)
				}
				var err error
				if back && how == "unchoose" {
					err = v.e.Sync(context.Background()) // it is marked leaving
				} else {
					err = end(t, v)
				}
				if all, _ := v.e.DB.Bindings(); err != nil || len(all) != 0 {
					t.Fatalf("%v, bindings %+v", err, all)
				}
				if back {
					if got := tree(t, v.root); !slices.Equal(got, []string{"Unsynced/Docs/a/2.txt"}) {
						t.Fatalf("on disk: %v", got)
					}
				}
			})
		}
	}
}

// The disk goes while an unchosen workspace is being removed from it: the rest goes when it is back.
func TestUnchooseGoesOnWhenItsDiskIsBack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps an open folder in its place")
	}
	v := setup(t, fewFiles)
	v.write("d.txt", "edited") // has nowhere to go without the sync folder
	disk := v.root + "-disk"
	makeRoot = func(string, fs.FileMode) error { return fs.ErrPermission }
	defer func() { makeRoot = os.MkdirAll }()
	testAfterAside = func() { testAfterAside = nil; rename(t, v.root, disk) }
	defer func() { testAfterAside = nil }()
	if err := v.e.Choose(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if all, _ := v.e.DB.Leaving(); len(all) != 1 || !missing(v.root) {
		t.Fatalf("leaving %+v, sync folder gone %v", all, missing(v.root))
	}
	rename(t, disk, v.root)
	v.sync()
	if all, _ := v.e.DB.Bindings(); len(all) != 0 {
		t.Fatalf("still bound: %+v", all)
	}
	if got := contents(t, v.root); !slices.Equal(got, []string{"Unsynced/Docs/d.txt=edited"}) {
		t.Fatalf("on disk: %v", got)
	}
}

// Without a synced copy nothing is left to remove, so nothing waits for the disk.
func TestEvictWithoutCopiesDoesNotWait(t *testing.T) {
	for how, end := range ending {
		t.Run(how, func(t *testing.T) {
			v := setup(t, map[string]string{})
			rename(t, v.root, v.root+"-disk")
			makeRoot = func(string, fs.FileMode) error { return fs.ErrPermission }
			defer func() { makeRoot = os.MkdirAll }()
			if err := end(t, v); err != nil {
				t.Fatal(err)
			}
			if all, _ := v.e.DB.Bindings(); len(all) != 0 {
				t.Fatalf("still bound: %+v", all)
			}
		})
	}
}
