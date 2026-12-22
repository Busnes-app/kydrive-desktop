package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

var fewFiles = map[string]string{"a/1.txt": "1", "a/2.txt": "2", "b.txt": "b", "c/3.txt": "3", "d.txt": "d"}

func held(v *env) int {
	v.t.Helper()
	ws, err := v.e.DB.Workspaces()
	if err != nil || len(ws) != 1 {
		v.t.Fatalf("%v %v", ws, err)
	}
	return ws[0].Deletes
}

// all fails unless the server still has every file of fewFiles.
func (v *env) all(when string) {
	v.t.Helper()
	want := []string{"a/1.txt", "a/2.txt", "b.txt", "c/3.txt", "d.txt"}
	got := v.r.Paths(v.t, v.ws)
	got = slices.DeleteFunc(slices.Clone(got), func(p string) bool { return !slices.Contains(want, p) })
	slices.Sort(got)
	if !slices.Equal(got, want) {
		v.t.Fatalf("%s: the server has %v, want %v", when, got, want)
	}
}

func rename(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

func mkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.Mkdir(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

// inScan runs f once, before the scan takes in the path that ends in at.
func inScan(t *testing.T, at string, f func()) {
	done := false
	testInScan = func(p string) {
		if !done && strings.HasSuffix(filepath.ToSlash(p), at) {
			done = true
			f()
		}
	}
	t.Cleanup(func() {
		testInScan = nil
		if !done {
			t.Errorf("the scan never came to %s", at)
		}
	})
}

// A disk that goes while its folder is scanned deletes nothing on the server, whatever is left
// in its place, and nothing waits for a confirmation. Once it is back, everything goes on.
func TestDiskPulledDuringTheScan(t *testing.T) {
	for _, at := range []string{"/Docs", "/a", "/a/2.txt", "/d.txt"} {
		for name, left := range map[string]func(t *testing.T, v *env){
			"nothing":                    func(*testing.T, *env) {},
			"an empty mount point":       func(t *testing.T, v *env) { mkdir(t, v.root) },
			"an empty workspace folder":  func(t *testing.T, v *env) { mkdir(t, v.root); mkdir(t, v.path("")) },
			"a file in its place":        func(t *testing.T, v *env) { os.WriteFile(v.root, nil, 0o600) },
			"another disk's own folders": func(t *testing.T, v *env) { os.MkdirAll(v.path("a"), 0o755) },
		} {
			t.Run(strings.TrimPrefix(at, "/")+", "+name, func(t *testing.T) {
				v := setup(t, fewFiles)
				if runtime.GOOS == "windows" && at != "/d.txt" {
					t.Skip("Windows keeps a folder being read in its place")
				}
				disk := v.root + "-disk"
				inScan(t, at, func() {
					rename(t, v.root, disk)
					left(t, v)
				})
				err := v.e.Sync(context.Background())
				v.all("after the pass")
				if n := held(v); n != 0 {
					t.Fatalf("%d deletes wait for a confirmation (%v)", n, err)
				}
				testInScan = nil
				os.RemoveAll(v.root)
				rename(t, disk, v.root)
				v.write("new.txt", "new")
				os.Remove(v.path("d.txt"))
				v.sync()
				if got := v.r.Paths(t, v.ws); len(got) != 5 || slices.Contains(got, "d.txt") || held(v) != 0 {
					t.Fatalf("once back: the server has %v, %d held", got, held(v))
				}
			})
		}
	}
}

// A disk that is away for a moment, and back before the scan ends, deletes nothing either.
func TestDiskAwayForAMomentDuringTheScan(t *testing.T) {
	v := setup(t, fewFiles)
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps a folder being read in its place")
	}
	disk := v.root + "-disk"
	testInScan = func(p string) {
		switch filepath.Base(p) {
		case "a":
			rename(t, v.root, disk)
		case "b.txt":
			if _, err := os.Lstat(disk); err == nil {
				rename(t, disk, v.root)
			}
		}
	}
	t.Cleanup(func() { testInScan = nil })
	// What the scan could not see in a is there again when it is looked for.
	moved := false
	inA := testInScan
	testInScan = func(p string) {
		if filepath.Base(p) == "a" && moved {
			return
		}
		moved = moved || filepath.Base(p) == "a"
		inA(p)
	}
	v.e.Sync(context.Background())
	v.all("after the pass")
	if held(v) != 0 || !v.e.Unsettled {
		t.Fatalf("%d held, unsettled %v; want a new scan soon", held(v), v.e.Unsettled)
	}
}

// Another folder in the place of the one that was synced (an empty mount point, or what a pull
// put there): the few files missing from it wait for the user, and nothing waits any more once
// the disk is back.
func TestDeletesInAnotherFolderWait(t *testing.T) {
	for _, pulled := range []bool{false, true} {
		t.Run(fmt.Sprintf("pulled=%v", pulled), func(t *testing.T) {
			v := setup(t, fewFiles)
			disk := v.path("") + "-disk"
			rename(t, v.path(""), disk)
			mkdir(t, v.path(""))
			n := 7 // two folders with them
			if pulled {
				v.r.Put(t, v.ws, "e.txt", []byte("e"))
			}
			for range 2 {
				v.sync()
				v.all("in another folder")
				if held(v) != n {
					t.Fatalf("%d held, want %d", held(v), n)
				}
			}
			if pulled && v.read("e.txt") != "e" {
				t.Fatal("the pull did not write into the folder")
			}
			os.RemoveAll(v.path(""))
			rename(t, disk, v.path(""))
			if pulled {
				v.write("e.txt", "e")
			}
			v.sync()
			v.all("once back")
			if held(v) != 0 {
				t.Fatalf("%d still held once back", held(v))
			}
			os.Remove(v.path("b.txt"))
			v.sync()
			if slices.Contains(v.r.Paths(t, v.ws), "b.txt") {
				t.Fatal("an ordinary delete waits after the disk came back")
			}
		})
	}
}

// The user's answer for another folder: confirmed, the items go; refused, they come back and
// that folder is the synced one from then on.
func TestAnsweringDeletesInAnotherFolder(t *testing.T) {
	for _, allow := range []bool{true, false} {
		t.Run(fmt.Sprintf("allow=%v", allow), func(t *testing.T) {
			v := setup(t, fewFiles)
			os.RemoveAll(v.path(""))
			mkdir(t, v.path(""))
			v.sync()
			if err := v.e.ConfirmDeletes(v.ws, allow); err != nil {
				t.Fatal(err)
			}
			v.sync()
			if allow {
				if got := v.r.Paths(t, v.ws); len(got) != 0 {
					t.Fatalf("the server still has %v", got)
				}
				v.write("one.txt", "1")
				v.write("two.txt", "2")
				v.sync()
				os.Remove(v.path("one.txt"))
				v.sync()
				if got := v.r.Paths(t, v.ws); !slices.Equal(got, []string{"two.txt"}) {
					t.Fatalf("the server has %v", got)
				}
				return
			}
			v.all("refused")
			if v.read("a/1.txt") != "1" || held(v) != 0 {
				t.Fatal("not restored")
			}
			os.Remove(v.path("b.txt"))
			v.sync()
			if slices.Contains(v.r.Paths(t, v.ws), "b.txt") {
				t.Fatal("an ordinary delete waits after a refusal")
			}
		})
	}
}

// A confirmation covers what the user was told: a disk that goes after it takes nothing along.
func TestConfirmationCoversOnlyWhatWasTold(t *testing.T) {
	files := map[string]string{}
	for i := range 30 {
		files[fmt.Sprintf("f%02d.txt", i)] = "x"
	}
	for _, there := range []bool{false, true} {
		t.Run(fmt.Sprintf("folder=%v", there), func(t *testing.T) {
			v := setup(t, files)
			for i := range 25 {
				os.Remove(v.path(fmt.Sprintf("f%02d.txt", i)))
			}
			v.sync()
			if err := v.e.ConfirmDeletes(v.ws, true); err != nil {
				t.Fatal(err)
			}
			rename(t, v.path(""), v.path("")+"-disk")
			if there {
				mkdir(t, v.path(""))
			}
			v.sync()
			if n := len(v.r.Paths(t, v.ws)); n != 30 || held(v) != 30 {
				t.Fatalf("the server has %d files, %d held; want 30 and 30", n, held(v))
			}
		})
	}
}

// An empty folder in the place of a synced one inside the workspace can be the mount point of
// a disk that is not there: its files wait. One with other files in it is how an app saves a
// document that is a folder: what it left out is deleted.
func TestFolderReplacedInsideTheWorkspace(t *testing.T) {
	v := setup(t, fewFiles)
	disk := v.root + "-disk"
	rename(t, v.path("a"), disk)
	mkdir(t, v.path("a"))
	v.sync()
	v.all("in an empty folder")
	if held(v) != 2 {
		t.Fatalf("%d held, want 2", held(v))
	}
	os.Remove(v.path("a"))
	rename(t, disk, v.path("a"))
	v.sync()
	if held(v) != 0 {
		t.Fatalf("%d still held once back", held(v))
	}
	rename(t, v.path("a"), disk)
	mkdir(t, v.path("a"))
	v.write("a/1.txt", "1 again")
	v.sync()
	if got := v.r.Paths(t, v.ws); slices.Contains(got, "a/2.txt") || !slices.Contains(got, "a/1.txt") || held(v) != 0 {
		t.Fatalf("the server has %v, %d held", got, held(v))
	}
	// Seen whole, the new folder is the synced one: emptied by hand, it does not wait.
	v.sync()
	os.Remove(v.path("a/1.txt"))
	v.sync()
	if got := v.r.Paths(t, v.ws); slices.Contains(got, "a/1.txt") || held(v) != 0 {
		t.Fatalf("emptied by hand: the server has %v, %d held", got, held(v))
	}
}

// What the listings say of a path below a folder that went between two of them, below a file
// that took a folder's place, and of one that is there.
func TestSightOfAPath(t *testing.T) {
	v := setup(t, fewFiles)
	ws, _ := v.e.DB.Workspaces()
	items, _ := v.e.DB.Items(v.ws)
	see := v.e.sight(ws[0], "1", items)
	check := func(p string, want bool) {
		t.Helper()
		if gone, other, err := see.gone(p); gone != want || other || err != nil {
			t.Errorf("%s: gone %v, other %v, %v; want gone %v", p, gone, other, err, want)
		}
	}
	check("b.txt", false)
	check("x.txt", true)
	check("x/y.txt", true)
	os.RemoveAll(v.path("a"))
	check("a/1.txt", false) // listed a moment ago
	os.RemoveAll(v.path("c"))
	v.write("c", "a file")
	see = v.e.sight(ws[0], "1", items)
	check("c/3.txt", true)
	check("a/1.txt", true)
}

// An empty folder is not taken for the synced one while what is missing from it only waits
// for the server.
func TestFolderIsRecordedOnlyWhenSeenWhole(t *testing.T) {
	v := setup(t, fewFiles)
	id := v.e.DB.Get(folderKey(v.ws))
	items, _ := v.e.DB.Items(v.ws)
	for _, it := range items {
		it.HeadBack = true
		if err := v.e.DB.PutItem(it); err != nil {
			t.Fatal(err)
		}
	}
	rename(t, v.path(""), v.path("")+"-disk")
	mkdir(t, v.path(""))
	v.sync()
	if got := v.e.DB.Get(folderKey(v.ws)); id == "" || got != id || held(v) != 0 {
		t.Fatalf("recorded %q, then %q; %d held", id, got, held(v))
	}
}

// A refusal takes back a confirmation given before it.
func TestRefusalTakesBackAConfirmation(t *testing.T) {
	v := setup(t, fewFiles)
	os.RemoveAll(v.path(""))
	v.sync()
	for _, allow := range []bool{true, false} {
		if err := v.e.ConfirmDeletes(v.ws, allow); err != nil {
			t.Fatal(err)
		}
	}
	if ws, _ := v.e.DB.Workspaces(); ws[0].AllowDeletes != 0 {
		t.Fatalf("%d still allowed", ws[0].AllowDeletes)
	}
	v.sync()
	v.all("refused")
}

// A workspace synced before its folder was recorded: a small delete goes, an empty folder waits.
func TestFolderNotRecordedYet(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprintf("empty=%v", empty), func(t *testing.T) {
			v := setup(t, fewFiles)
			if err := v.e.DB.Set(folderKey(v.ws), ""); err != nil {
				t.Fatal(err)
			}
			os.Remove(v.path("b.txt"))
			if empty {
				rename(t, v.path(""), v.path("")+"-disk")
				mkdir(t, v.path(""))
			}
			v.sync()
			if n := len(v.r.Paths(t, v.ws)); empty && (n != 5 || held(v) != 7) || !empty && (n != 4 || held(v) != 0) {
				t.Fatalf("the server has %d files, %d held", n, held(v))
			}
		})
	}
}

// Deleting everything in a small workspace by hand needs no confirmation: its folder is still
// the one that was synced. Nor does a folder copied back from another disk, once seen whole.
func TestOrdinaryDeletesStillGo(t *testing.T) {
	v := setup(t, fewFiles)
	old := v.path("") + "-old"
	rename(t, v.path(""), old)
	if err := os.CopyFS(v.path(""), os.DirFS(old)); err != nil {
		t.Fatal(err)
	}
	v.sync()
	for _, p := range []string{"a", "b.txt", "c", "d.txt"} {
		os.RemoveAll(v.path(p))
	}
	v.sync()
	if got := v.r.Paths(t, v.ws); len(got) != 0 || held(v) != 0 {
		t.Fatalf("the server has %v, %d held", got, held(v))
	}
}

// Choosing a workspace again starts with a new folder.
func TestFolderRecordGoesWithTheWorkspace(t *testing.T) {
	v := setup(t, fewFiles)
	if v.e.DB.Get(folderKey(v.ws)) == "" {
		t.Fatal("not recorded")
	}
	if err := v.e.Choose(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got := v.e.DB.Get(folderKey(v.ws)); got != "" {
		t.Fatalf("%q left after an unchoose", got)
	}
}
