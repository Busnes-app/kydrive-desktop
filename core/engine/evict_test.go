package engine

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/Busnes-app/kydrive-desktop/core/brand"
)

// ending are the ways a whole workspace goes without an order of the server's.
var ending = map[string]func(t *testing.T, v *env) error{
	"unchoose": func(_ *testing.T, v *env) error { return v.e.Choose(context.Background(), nil) },
	"lost access": func(t *testing.T, v *env) error {
		w, err := v.e.workspace(v.ws)
		if err != nil {
			t.Fatal(err)
		}
		return v.e.lose(w, deleteFacts{Cause: causeLost, First: listAbsent, Second: listAbsent, Probe: probeRefused, Identity: identitySame, Counted: true})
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
			if all, _ := v.e.DB.Bindings(); len(all) != 0 || v.told("so the files in it were left on this "+brand.Device) != 1 {
				t.Fatalf("still bound: %+v, told %d times", all, v.told("so the files in it were left on this "+brand.Device))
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
			if all, _ := v.e.DB.Bindings(); len(all) != 0 || v.told("so the files in it were left on this "+brand.Device) != 1 {
				t.Fatalf("still bound: %+v, told %d times", all, v.told("so the files in it were left on this "+brand.Device))
			}
		})
	}
}

// The sync folder is away when the workspace goes: the workspace stays on record until its disk
// is back, and goes then. So it does where the sync folder was only moved or renamed: the folder it was
// in is still there then, and so may a new sync folder be, made for another workspace.
func TestEvictWaitsForTheSyncFolder(t *testing.T) {
	for how, end := range ending {
		for _, again := range []bool{false, true} {
			t.Run(how+map[bool]string{false: "", true: ", made again"}[again], func(t *testing.T) {
				v := setup(t, fewFiles)
				v.write("a/2.txt", "edited") // not uploaded yet
				disk := v.root + "-disk"
				rename(t, v.root, disk)
				if again {
					mkdir(t, v.root)
				}
				for range 2 {
					err := end(t, v)
					if how != "unchoose" && !errors.Is(err, errNotThere) || how == "unchoose" && err != nil {
						t.Fatal(err)
					}
					if all, _ := v.e.DB.Bindings(); len(all) != 1 || missing(v.root) == again {
						t.Fatalf("bindings %+v, sync folder gone %v", all, missing(v.root))
					}
					reopen(t, v)
				}
				if how == "unchoose" {
					if err := v.e.Sync(context.Background()); !errors.Is(err, errNotThere) {
						t.Fatalf("a pass without the sync folder: %v", err)
					}
				}
				if again {
					if err := os.Remove(v.root); err != nil {
						t.Fatal(err)
					}
				}
				rename(t, disk, v.root)
				var err error
				if how == "unchoose" {
					err = v.e.Sync(context.Background()) // it is marked leaving
				} else {
					err = end(t, v)
				}
				if all, _ := v.e.DB.Bindings(); err != nil || len(all) != 0 {
					t.Fatalf("%v, bindings %+v", err, all)
				}
				if got := tree(t, v.root); !slices.Equal(got, []string{"Unsynced/Docs/a/2.txt"}) {
					t.Fatalf("on disk: %v", got)
				}
			})
		}
	}
}

func idAt(p string) string { id, _ := IDAt(p); return id }

// away takes the disk of the sync folder away, mounted at the sync folder or at the folder it is in,
// and leaves the empty mount point; back connects it again.
var away = map[string]func(t *testing.T, v *env) (back func()){
	"the sync folder": func(t *testing.T, v *env) func() { return v.pull(true) },
	"the folder it is in": func(t *testing.T, v *env) func() {
		up := filepath.Dir(v.root)
		rename(t, up, up+"-disk")
		mkdir(t, up)
		return func() {
			if err := os.RemoveAll(up); err != nil {
				t.Fatal(err)
			}
			rename(t, up+"-disk", up)
		}
	},
}

// inMount is setup with the sync folder in a folder of its own, which a disk can be mounted at.
func inMount(t *testing.T, files map[string]string) *env {
	v := setup(t, files)
	up := filepath.Join(t.TempDir(), "mount")
	mkdir(t, up)
	rename(t, v.root, filepath.Join(up, "KyDrive"))
	v.root = filepath.Join(up, "KyDrive")
	v.e.Root = v.root
	v.sync()
	return v
}

// The disk goes and leaves its empty mount point, where the sync folder could be made again: the
// workspace stays on record until the disk is back, across restarts, and nothing is made there.
func TestEvictWaitsBehindAnEmptyMountPoint(t *testing.T) {
	for how, end := range ending {
		for at, pull := range away {
			t.Run(how+", "+at, func(t *testing.T) {
				v := inMount(t, fewFiles)
				v.write("a/2.txt", "edited")
				back := pull(t, v)
				for range 2 {
					if err := end(t, v); how != "unchoose" && !errors.Is(err, errNotThere) || how == "unchoose" && err != nil {
						t.Fatal(err)
					}
					if all, _ := v.e.DB.Bindings(); len(all) != 1 || missing(v.root) == (at == "the sync folder") || !missing(v.path("")) {
						t.Fatalf("bindings %+v, made %v, %v", all, !missing(v.root), !missing(v.path("")))
					}
					reopen(t, v)
				}
				back()
				var err error
				if how == "unchoose" {
					err = v.e.Sync(context.Background()) // it is marked leaving
				} else {
					err = end(t, v)
				}
				if all, _ := v.e.DB.Bindings(); err != nil || len(all) != 0 {
					t.Fatalf("%v, bindings %+v", err, all)
				}
				if got := tree(t, v.root); !slices.Equal(got, []string{"Unsynced/Docs/a/2.txt"}) {
					t.Fatalf("on disk: %v", got)
				}
			})
		}
	}
}

// folderAway takes the folder at rel, "" being the workspace folder, away, as when it was moved or
// renamed, or a disk mounted there was disconnected; back puts it back.
var folderAway = map[string]func(t *testing.T, v *env, rel string) (back func()){
	"moved": func(t *testing.T, v *env, rel string) func() {
		rename(t, v.path(rel), v.root+"-elsewhere")
		return func() { rename(t, v.root+"-elsewhere", v.path(rel)) }
	},
	"an empty mount point": func(t *testing.T, v *env, rel string) func() {
		synced := v.swapped(rel, nil)
		v.write(filepath.Join(rel, ".DS_Store"), "")
		return func() {
			if err := os.RemoveAll(v.path(rel)); err != nil {
				t.Fatal(err)
			}
			rename(t, synced, v.path(rel))
		}
	},
}

// waitsFor fails unless the workspace stays on record when it ends, however often, with how to end that.
func (v *env) waitsFor(t *testing.T, how string) {
	t.Helper()
	for range 2 {
		err := ending[how](t, v)
		if how == "unchoose" {
			if err != nil {
				t.Fatal(err)
			}
			err = v.e.Sync(context.Background()) // it is marked leaving
		}
		if err == nil || !strings.Contains(err.Error(), rootGone) {
			t.Fatal(err)
		}
		if all, _ := v.e.DB.Bindings(); len(all) != 1 {
			t.Fatalf("bindings %+v", all)
		}
		reopen(t, v)
	}
}

// ends has the workspace end now.
func (v *env) ends(t *testing.T, how string) {
	t.Helper()
	err := error(nil)
	if how == "unchoose" {
		err = v.e.Sync(context.Background())
	} else {
		err = ending[how](t, v)
	}
	if all, _ := v.e.DB.Bindings(); err != nil || len(all) != 0 {
		t.Fatalf("%v, bindings %+v", err, all)
	}
}

// The sync folder is there, only the workspace folder or one in it is not: its copies can be elsewhere,
// so the workspace stays on record, and goes once the folder is back.
func TestEvictWaitsForAFolder(t *testing.T) {
	for how := range ending {
		for what, move := range folderAway {
			for _, rel := range []string{"", "a", "a/deep"} {
				t.Run(how+", "+what+", "+rel, func(t *testing.T) {
					v := setup(t, with(fewFiles, "a/deep/4.txt", "4"))
					v.write("a/deep/4.txt", "edited") // not uploaded yet
					back := move(t, v, rel)
					v.waitsFor(t, how)
					back()
					v.ends(t, how)
					if got := tree(t, v.root); !slices.Equal(got, []string{"Unsynced/Docs/a/deep/4.txt"}) || !missing(v.path("")) {
						t.Fatalf("on disk: %v", got)
					}
				})
			}
		}
	}
}

// The same with an edit left under a hidden name in it, or in a folder in it that is moved away: its
// record is all that leads to it.
func TestEvictWaitsForTheFolderOfAnAside(t *testing.T) {
	for how := range ending {
		for _, rel := range []string{"", "a"} {
			t.Run(how+", "+rel, func(t *testing.T) {
				v := setup(t, map[string]string{"a/b.txt": "server"})
				v.write("a/b.txt", "edited")
				v.crashAside("a/b.txt")
				if err := v.e.DB.DropTree(v.ws, "a/b.txt"); err != nil { // so only the aside is waited for
					t.Fatal(err)
				}
				rename(t, v.path(rel), v.root+"-elsewhere")
				v.waitsFor(t, how)
				if len(v.asides()) != 1 {
					t.Fatalf("recorded %v", v.asides())
				}
				rename(t, v.root+"-elsewhere", v.path(rel))
				v.ends(t, how)
				if got := contents(t, v.root); !slices.Equal(got, []string{"Unsynced/Docs/a/b.txt=edited"}) {
					t.Fatalf("on disk: %v", got)
				}
			})
		}
	}
}

// The workspace folder goes while the removal is at work, before it is gone through.
func TestEvictWaitsForAWorkspaceFolderThatGoesMeanwhile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps an open folder in its place")
	}
	defer func() { testBeforeRecover = nil }()
	for how := range ending {
		t.Run(how, func(t *testing.T) {
			v := setup(t, map[string]string{"a/b.txt": "server", "c.txt": "c"})
			v.crashAside("a/b.txt")
			testBeforeRecover = func() { testBeforeRecover = nil; rename(t, v.path(""), v.root+"-elsewhere") }
			ending[how](t, v)
			if all, _ := v.e.DB.Bindings(); len(all) != 1 {
				t.Fatalf("bindings %+v", all)
			}
			rename(t, v.root+"-elsewhere", v.path(""))
			v.ends(t, how)
			if got := tree(t, v.root); len(got) != 0 {
				t.Fatalf("on disk: %v", got)
			}
		})
	}
}

// A person says that the workspace folder is not coming back, or that they deleted it: every workspace
// that waits goes, and what was said counts for no later one.
func TestEvictOfAFolderThatIsGone(t *testing.T) {
	for how := range ending {
		for what, move := range folderAway {
			for _, rel := range []string{"", "a"} {
				t.Run(how+", "+what+", "+rel, func(t *testing.T) {
					v := setup(t, fewFiles)
					second := Workspace{ID: "second", Name: "Second", Dir: "Second"}
					err := errors.Join(v.e.DB.PutWorkspace(second), v.e.DB.SetLeaving("second", causeUnchoose),
						v.e.DB.PutItem(Item{ID: "d", Workspace: "second", Path: "d", Kind: "folder", State: "synced"}),
						v.e.DB.PutItem(Item{ID: "f", Workspace: "second", Path: "d/f.txt", Kind: "file", State: "synced"}))
					if rel != "" { // there too only a folder in it is away
						err = errors.Join(err, os.Mkdir(filepath.Join(v.root, "Second"), 0o755))
					}
					if err != nil {
						t.Fatal(err)
					}
					move(t, v, rel)
					gone := filepath.Join(v.root, rootGone)
					mkdir(t, gone)
					if err := ending[how](t, v); err != nil {
						t.Fatal(err)
					}
					if all, _ := v.e.DB.Bindings(); len(all) != 1 || missing(gone) {
						t.Fatalf("bindings %+v, what was said is gone %v", all, missing(gone))
					}
					if err := v.e.Sync(context.Background()); err != nil {
						t.Fatal(err)
					}
					if all, _ := v.e.DB.Bindings(); len(all) != 0 || !missing(gone) {
						t.Fatalf("bindings %+v, %s stayed %v", all, rootGone, !missing(gone))
					}
				})
			}
		}
	}
	t.Run("said for nothing", func(t *testing.T) {
		v := setup(t, fewFiles)
		mkdir(t, filepath.Join(v.root, rootGone))
		v.sync()
		if !missing(filepath.Join(v.root, rootGone)) {
			t.Fatal("it would count for a folder that goes later")
		}
	})
}

// Where no synced copy is recorded, or the folder is the synced one and only its files are gone,
// nothing is left to wait for.
func TestEvictWithNothingLeftDoesNotWait(t *testing.T) {
	for how, end := range ending {
		for what, change := range map[string]func(v *env) error{
			"no copy recorded": func(v *env) error {
				_, err := v.e.DB.db.Exec(`DELETE FROM items`)
				return errors.Join(err, os.RemoveAll(v.path("")))
			},
			"its files deleted": func(v *env) error {
				var err error
				for p := range fewFiles {
					err = errors.Join(err, os.Remove(v.path(p)))
				}
				return err
			},
		} {
			t.Run(how+", "+what, func(t *testing.T) {
				v := setup(t, fewFiles)
				if err := errors.Join(change(v), end(t, v)); err != nil {
					t.Fatal(err)
				}
				if all, _ := v.e.DB.Bindings(); len(all) != 0 || !missing(v.path("")) {
					t.Fatalf("still bound: %+v, folder there %v", all, !missing(v.path("")))
				}
			})
		}
	}
}

// The same for a folder in the workspace: with no copies recorded in it, nothing is waited for.
func TestEvictDoesNotWaitForAFolderWithNothingInIt(t *testing.T) {
	for how, end := range ending {
		for what, move := range folderAway {
			t.Run(how+", "+what, func(t *testing.T) {
				v := setup(t, fewFiles)
				for _, p := range []string{"a/1.txt", "a/2.txt"} {
					if err := errors.Join(os.Remove(v.path(p)), v.e.DB.DropTree(v.ws, p)); err != nil {
						t.Fatal(err)
					}
				}
				move(t, v, "a")
				if err := end(t, v); err != nil {
					t.Fatal(err)
				}
				if all, _ := v.e.DB.Bindings(); len(all) != 0 {
					t.Fatalf("still bound: %+v", all)
				}
			})
		}
	}
}

// A disk that never comes back: a folder kydrive-gone where the sync folder was ends the wait for
// every workspace, and an unlink that keeps files ends it too.
func TestEvictFromADiskThatIsGone(t *testing.T) {
	for how, end := range ending {
		for at, pull := range away {
			t.Run(how+", "+at, func(t *testing.T) {
				v := inMount(t, fewFiles)
				second := Workspace{ID: "second", Name: "Second", Dir: "Second"}
				if err := errors.Join(v.e.DB.PutWorkspace(second),
					v.e.DB.PutItem(Item{ID: "f", Workspace: "second", Path: "f.txt", Kind: "file", State: "synced"})); err != nil {
					t.Fatal(err)
				}
				pull(t, v)
				if err := v.e.leave(second, causeUnchoose); !errors.Is(err, errNotThere) || !strings.Contains(err.Error(), rootGone) {
					t.Fatal(err)
				}
				gone := filepath.Join(v.root, rootGone)
				if err := os.MkdirAll(gone, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(end(t, v), v.e.leave(second, causeUnchoose)); err != nil {
					t.Fatal(err)
				}
				if all, _ := v.e.DB.Bindings(); len(all) != 0 || !missing(gone) {
					t.Fatalf("still bound: %+v, the folder stayed %v", all, !missing(gone))
				}
			})
		}
		t.Run(how+", unlinked", func(t *testing.T) {
			v := setup(t, fewFiles)
			v.pull(true)
			end(t, v)
			if err := v.e.StartRelease(); err != nil {
				t.Fatal(err)
			}
			if all, _ := v.e.DB.Bindings(); len(all) != 0 {
				t.Fatalf("still bound: %+v", all)
			}
		})
	}
}

// An empty folder in the place of the workspace folder that cannot be told from it, on a disk that does
// not say when a folder was made or right after an update, may be a mount point: the workspace waits too.
func TestEvictWaitsBehindAFolderItCannotTell(t *testing.T) {
	real := folderID
	defer func() { folderID = real }()
	for how, end := range ending {
		for name, change := range map[string]func(v *env){
			"no creation time": func(v *env) {
				folderID = func(id uint64, _ int64) string { return real(id, 0) }
				v.sync()
			},
			"no record": func(v *env) { v.e.DB.Set(folderKey(v.ws), "") },
		} {
			t.Run(how+", "+name, func(t *testing.T) {
				folderID = real
				v := setup(t, fewFiles)
				change(v)
				v.swapped("", nil)
				if err := end(t, v); how != "unchoose" && !errors.Is(err, errNotThere) || how == "unchoose" && err != nil {
					t.Fatal(err)
				}
				if all, _ := v.e.DB.Bindings(); len(all) != 1 {
					t.Fatalf("bindings %+v", all)
				}
			})
		}
	}
}

// A sync folder that is made in an empty mount point is not taken for the one on the disk.
func TestEvictWaitsWithASyncFolderMadeInTheMountPoint(t *testing.T) {
	v := inMount(t, fewFiles)
	away["the folder it is in"](t, v)
	mkdir(t, v.root)
	if err := ending["lost access"](t, v); !errors.Is(err, errNotThere) {
		t.Fatal(err)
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
			if err := end(t, v); err != nil {
				t.Fatal(err)
			}
			if all, _ := v.e.DB.Bindings(); len(all) != 0 {
				t.Fatalf("still bound: %+v", all)
			}
		})
	}
}

// What is saved in a folder after an evict went through it keeps the binding until a later pass has
// moved it to Unsynced/.
func TestEvictKeepsWhatIsSavedMeanwhile(t *testing.T) {
	for name, end := range ending {
		for _, rel := range []string{"late.txt", "a/late.txt", "a/new/late.txt"} {
			for _, last := range []bool{false, true} { // right before that folder is removed
				t.Run(name+", "+rel+", last="+strconv.FormatBool(last), func(t *testing.T) {
					v := setup(t, map[string]string{"a/1.txt": "1", "b.txt": "b"})
					defer func() { testBeforeSweep, testBeforeDrop = nil, nil }()
					save := func() {
						testBeforeSweep, testBeforeDrop = nil, nil
						os.MkdirAll(filepath.Dir(v.path(rel)), 0o755)
						v.write(rel, "late")
					}
					if testBeforeSweep = save; last {
						testBeforeSweep = nil
						in, _, _ := strings.Cut(rel, "/")
						testBeforeDrop = func(at string) {
							if in == "late.txt" && at == filepath.Clean(v.path("")) || at == v.path(in) {
								save()
							}
						}
					}
					if err := end(t, v); (name == "lost access") != errors.Is(err, errLate) || !slices.Equal(contents(t, v.root), []string{"Docs/" + rel + "=late"}) {
						t.Fatalf("%v, on disk %v", err, contents(t, v.root))
					}
					if all, _ := v.e.DB.Bindings(); len(all) != 1 {
						t.Fatalf("%d bound", len(all))
					}
					reopen(t, v)
					again := end
					if name == "unchoose" {
						again = func(_ *testing.T, v *env) error { return v.e.Sync(t.Context()) } // it is leaving
					}
					if err := again(t, v); err != nil || !slices.Equal(contents(t, v.root), []string{"Unsynced/Docs/" + rel + "=late"}) || !missing(v.path("")) {
						t.Fatalf("%v, on disk %v", err, contents(t, v.root))
					}
					if all, _ := v.e.DB.Bindings(); len(all) != 0 {
						t.Fatalf("%d bound", len(all))
					}
				})
			}
		}
	}
}

// The workspace folder, or one in it, is moved away right before it would be removed, with a file saved in
// it: the workspace is not done with, and the file goes to Unsynced/ once the folder is back.
func TestEvictIsNotDoneWhileItsFolderIsMovedAway(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps an open folder in its place")
	}
	defer func() { testBeforeSweep, testBeforeDrop = nil, nil }()
	for how, end := range ending {
		for _, rel := range []string{"", "a"} {
			for _, last := range []bool{false, true} {
				t.Run(how+", Docs/"+rel+", last="+strconv.FormatBool(last), func(t *testing.T) {
					v := setup(t, fewFiles)
					at, moved := filepath.Clean(v.path(rel)), v.root+"-moved"
					move := func() {
						testBeforeSweep, testBeforeDrop = nil, nil
						v.write(filepath.Join(rel, "late.txt"), "late")
						rename(t, at, moved)
					}
					if testBeforeSweep = move; last {
						testBeforeSweep = nil
						testBeforeDrop = func(p string) {
							if p == at {
								move()
							}
						}
					}
					if err := end(t, v); how != "unchoose" && !errors.Is(err, errWent) || how == "unchoose" && err != nil {
						t.Fatal(err)
					}
					if all, _ := v.e.DB.Bindings(); len(all) != 1 {
						t.Fatalf("%d bound", len(all))
					}
					if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
						t.Fatal(err)
					}
					rename(t, moved, at)
					again := end
					if how == "unchoose" {
						again = func(_ *testing.T, v *env) error { return v.e.Sync(t.Context()) } // it is leaving
					}
					if err := again(t, v); err != nil || !slices.Equal(contents(t, v.root), []string{"Unsynced/Docs/" + filepath.ToSlash(filepath.Join(rel, "late.txt")) + "=late"}) {
						t.Fatalf("%v, on disk %v", err, contents(t, v.root))
					}
					if all, _ := v.e.DB.Bindings(); len(all) != 0 {
						t.Fatalf("%d bound", len(all))
					}
				})
			}
		}
	}
}

// The same for a folder in it that stays, because one in it is another one: what is saved in it goes to
// Unsynced/ once it is back.
func TestEvictIsNotDoneWhileAFolderThatStaysIsMovedAway(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps an open folder in its place")
	}
	defer func() { testBeforeSweep = nil }()
	for how, end := range ending {
		t.Run(how, func(t *testing.T) {
			v := setup(t, map[string]string{"a/in/1.txt": "1", "a/2.txt": "2", "b.txt": "b"})
			v.swapped("a/in", map[string]string{"mine.txt": "mine"})
			moved := v.root + "-moved"
			testBeforeSweep = func() {
				testBeforeSweep = nil
				v.write("a/late.txt", "late")
				rename(t, v.path("a"), moved)
			}
			if err := end(t, v); how != "unchoose" && !errors.Is(err, errWent) || how == "unchoose" && err != nil {
				t.Fatal(err)
			}
			if all, _ := v.e.DB.Bindings(); len(all) != 1 {
				t.Fatalf("%d bound", len(all))
			}
			rename(t, moved, v.path("a"))
			again := end
			if how == "unchoose" {
				again = func(_ *testing.T, v *env) error { return v.e.Sync(t.Context()) } // it is leaving
			}
			if err := again(t, v); err != nil || !slices.Equal(contents(t, v.root), []string{"Docs/a/in/mine.txt=mine", "Unsynced/Docs/a/late.txt=late"}) {
				t.Fatalf("%v, on disk %v", err, contents(t, v.root))
			}
			if all, _ := v.e.DB.Bindings(); len(all) != 0 {
				t.Fatalf("%d bound", len(all))
			}
		})
	}
}

// The same with a folder in it that is left as it is, so that the workspace folder would stay too.
func TestEvictIsNotDoneWhileAKeptFolderIsMovedAway(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps an open folder in its place")
	}
	defer func() { testAfterAside = nil }()
	for how, end := range ending {
		t.Run(how, func(t *testing.T) {
			v := setup(t, map[string]string{"a/1.txt": "1", "b.txt": "b"})
			v.swapped("a", map[string]string{"mine.txt": "mine"})
			testAfterAside = func() { testAfterAside = nil; rename(t, filepath.Clean(v.path("")), v.root+"-moved") } // with b.txt, the last
			if err := end(t, v); how != "unchoose" && !errors.Is(err, errWent) || how == "unchoose" && err != nil {
				t.Fatal(err)
			}
			if all, _ := v.e.DB.Bindings(); len(all) != 1 {
				t.Fatalf("%d bound", len(all))
			}
		})
	}
}

// An empty folder that can't be removed, as where a disk is mounted, holds nothing to wait for; what
// is saved beside it meanwhile does.
func TestEvictLeavesAnEmptyFolder(t *testing.T) {
	lost := ending["lost access"]
	for _, in := range []string{"", "a"} {
		for _, late := range []bool{false, true} {
			t.Run("Docs/"+in+", late="+strconv.FormatBool(late), func(t *testing.T) {
				v := setup(t, map[string]string{"a/1.txt": "1", "b.txt": "b"})
				defer func() { dropFolder, testBeforeSweep = removeFolder, nil }()
				dropFolder = func(dir *os.Root, name string, was fs.FileInfo) error {
					if filepath.Join(dir.Name(), name) == filepath.Clean(v.path(in)) {
						return syscall.EBUSY
					}
					return removeFolder(dir, name, was)
				}
				if late {
					testBeforeSweep = func() { testBeforeSweep = nil; v.write("late.txt", "late") }
					if err := lost(t, v); !errors.Is(err, errLate) {
						t.Fatal(err)
					}
				}
				err := lost(t, v)
				if all, _ := v.e.DB.Bindings(); err != nil || len(all) != 0 || missing(v.path(in)) || late != slices.Equal(contents(t, v.root), []string{"Unsynced/Docs/late.txt=late"}) {
					t.Fatalf("%v, %d bound, on disk %v", err, len(all), contents(t, v.root))
				}
			})
		}
	}
}

// A folder deleted on the server goes with its synced files; what is saved in it meanwhile stays
// and is uploaded.
func TestRemovedFolderKeepsWhatIsSavedMeanwhile(t *testing.T) {
	v := setup(t, map[string]string{"a/1.txt": "1", "b.txt": "b"})
	testBeforeSweep = func() { testBeforeSweep = nil; v.write("a/late.txt", "late") }
	defer func() { testBeforeSweep = nil }()
	v.r.Remove(t, v.ws, "a")
	v.sync()
	if got := contents(t, v.root); !slices.Equal(got, []string{"Docs/a/late.txt=late", "Docs/b.txt=b"}) {
		t.Fatalf("on disk %v", got)
	}
	v.sync()
	if v.remote("a/late.txt") != "late" {
		t.Fatal("not uploaded")
	}
}

// The server deleted a folder that is not the synced one here any more, or that has such a folder in
// it: what is there stays until the person has said what to do with it. A whole copy of the synced
// folder is taken for it, as ever, and goes.
func TestServerRemovalLeavesAReplacedFolder(t *testing.T) {
	all := with(fewFiles, "a/sub/4.txt", "4", "a/sub/5.txt", "5")
	for _, rel := range []string{"a", "a/sub"} {
		for _, snapshot := range []bool{false, true} {
			t.Run(rel+", snapshot="+strconv.FormatBool(snapshot), func(t *testing.T) {
				v := setup(t, all)
				files := map[string]string{"4.txt": "4", "mine.txt": "mine"}
				if rel == "a" {
					files = map[string]string{"1.txt": "1", "sub/4.txt": "4", "mine.txt": "mine"}
				}
				v.swapped(rel, files)
				whole := "a" // a snapshot names each file, so those of the synced folder go
				if snapshot {
					whole = rel
				}
				before := contents(t, v.path(whole))
				v.r.Remove(t, v.ws, "a")
				if snapshot {
					w := v.binding()
					w.Cursor = -1
					if err := v.e.DB.PutWorkspace(w); err != nil {
						t.Fatal(err)
					}
				}
				for range 3 {
					v.sync()
				}
				if got := contents(t, v.path(whole)); !slices.Equal(got, before) || held(v) == 0 || v.told("Could not") != 0 {
					t.Fatalf("in the other folder %v, want %v; %d held", got, before, held(v))
				}
				if err := v.answer(true); err != nil {
					t.Fatal(err)
				}
				for range 3 {
					v.sync()
				}
				if got := contents(t, v.root); !slices.Contains(got, "Unsynced/Docs/"+rel+"/mine.txt=mine") || v.exists("a") || held(v) != 0 {
					t.Fatalf("answered: %v, %d held", got, held(v))
				}
			})
		}
		t.Run(rel+", a whole copy", func(t *testing.T) {
			v := setup(t, all)
			copyTree(t, v.path(rel), v.root+"-copy")
			rename(t, v.path(rel), v.root+"-synced")
			rename(t, v.root+"-copy", v.path(rel))
			v.r.Remove(t, v.ws, "a")
			for range 3 {
				v.sync()
			}
			if v.exists("a") || held(v) != 0 {
				t.Fatalf("on disk %v, %d held", contents(t, v.root), held(v))
			}
		})
		// A reader is not asked: the folder is theirs from here on.
		t.Run(rel+", a reader", func(t *testing.T) {
			f := newFake(t)
			v := setupOn(t, f, all)
			f.reader = true
			v.swapped(rel, map[string]string{"4.txt": "4", "mine.txt": "mine"})
			before := contents(t, v.path(rel))
			v.r.Remove(t, v.ws, "a")
			for range 2 {
				v.sync()
			}
			if got := contents(t, v.path("a")); len(got) != len(before) || !slices.Equal(contents(t, v.path(rel)), before) {
				t.Fatalf("on disk %v", contents(t, v.root))
			}
			if it, err := v.e.DB.ItemAt(v.ws, "a"); err != nil || it != nil || v.told("so the files in it were left on this "+brand.Device) != 1 {
				t.Fatalf("recorded %+v, %v, told %d times", it, err, v.told("so the files in it were left on this "+brand.Device))
			}
		})
	}
	// The folder a pull made for the workspace is no other one.
	t.Run("made here", func(t *testing.T) {
		v := setup(t, all)
		v.swapped("", map[string]string{"b.txt": "b"})
		if err := v.e.DB.Set(madeKey(v.ws), idAt(v.path(""))); err != nil {
			t.Fatal(err)
		}
		if err := v.e.evict(v.binding(), "b.txt", deleteFacts{Cause: causeFeed}); err != nil || v.exists("b.txt") {
			t.Fatal(err, contents(t, v.root))
		}
	})
	// The answer is for the folder it was asked about, not for the next one there.
	t.Run("answered, then another", func(t *testing.T) {
		v := setup(t, all)
		v.swapped("a", map[string]string{"1.txt": "1"})
		v.r.Remove(t, v.ws, "a")
		v.sync()
		if err := v.answer(true); err != nil {
			t.Fatal(err)
		}
		rename(t, v.path("a"), v.root+"-asked")
		v.write("a/1.txt", "1")
		if err := v.e.evict(v.binding(), "a", deleteFacts{Cause: causeFeed}); !errors.Is(err, errSwapped) || !v.exists("a/1.txt") {
			t.Fatal(err, contents(t, v.root))
		}
	})
	// It took the place just now, after the pull looked.
	for _, rel := range []string{"", "a", "a/sub"} {
		for _, at := range []string{"a", "a/sub/4.txt", "b.txt"} {
			if at == "b.txt" && rel != "" {
				continue
			}
			t.Run("meanwhile "+rel+", "+at, func(t *testing.T) {
				v := setup(t, all)
				v.swapped(rel, map[string]string{"4.txt": "4", "sub/4.txt": "4", "a/sub/4.txt": "4", "b.txt": "b"})
				before := contents(t, v.path(rel))
				err := v.e.evict(v.binding(), at, deleteFacts{Cause: causeFeed})
				if got := contents(t, v.path(rel)); !errors.Is(err, errSwapped) || !slices.Equal(got, before) {
					t.Fatalf("%v, in the other folder %v", err, got)
				}
				if it, err := v.e.DB.ItemAt(v.ws, at); err != nil || it == nil {
					t.Fatalf("not recorded: %v", err)
				}
			})
		}
	}
}
