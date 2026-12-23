package engine

import (
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-desktop/core/api"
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

// question is what the user is asked about the workspace.
func (v *env) question() Asked {
	v.t.Helper()
	ws, err := v.e.DB.Workspaces()
	if err != nil || len(ws) != 1 {
		v.t.Fatalf("%v %v", ws, err)
	}
	return ws[0].Asked
}

// answer answers the question as it is now.
func (v *env) answer(allow bool) error { return v.e.ConfirmDeletes(v.ws, v.question().ID, allow) }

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
			if err := v.answer(allow); err != nil {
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
			if err := v.answer(true); err != nil {
				t.Fatal(err)
			}
			rename(t, v.path(""), v.path("")+"-disk")
			if there {
				mkdir(t, v.path(""))
			} else {
				v.r.Put(t, v.ws, "f29.txt", []byte("y"))
			}
			v.sync()
			if !there && v.exists("") {
				t.Fatal("a pull made the folder again before the question")
			}
			if n := len(v.r.Paths(t, v.ws)); n != 30 || held(v) != 30 {
				t.Fatalf("the server has %d files, %d held; want 30 and 30", n, held(v))
			}
		})
	}
}

// Another folder in the place of a synced one inside the workspace can be the mount point of a
// disk that is not there: the files missing from it wait, also when it has files in it. That is
// how an app saves a document that is a folder too; once answered, it is the synced one.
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
	v.all("in another folder with a file in it")
	if held(v) != 1 {
		t.Fatalf("%d held, want 1", held(v))
	}
	if err := v.answer(true); err != nil {
		t.Fatal(err)
	}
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
	// Nor is one with a file in the place of a synced folder.
	os.Remove(v.path(""))
	rename(t, v.path("")+"-disk", v.path(""))
	mkdir(t, v.path("e"))
	v.sync()
	e, err := v.e.DB.ItemAt(v.ws, "e")
	if err != nil || e == nil {
		t.Fatalf("%v %v", e, err)
	}
	e.HeadBack = true
	if err := v.e.DB.PutItem(*e); err != nil {
		t.Fatal(err)
	}
	other := v.root + "-other"
	v.copyOf(other)
	os.Remove(filepath.Join(other, "e"))
	if err := os.WriteFile(filepath.Join(other, "e"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rename(t, v.path(""), v.root+"-disk")
	rename(t, other, v.path(""))
	w, _ := v.e.workspace(v.ws)
	if err := v.e.push(context.Background(), w); err != nil { // a pull would settle it first
		t.Fatal(err)
	}
	if got := v.e.DB.Get(folderKey(v.ws)); got != id {
		t.Fatalf("recorded %q, then %q with a file in a folder's place", id, got)
	}
}

// A refusal takes back a confirmation given before it.
func TestRefusalTakesBackAConfirmation(t *testing.T) {
	v := setup(t, fewFiles)
	os.RemoveAll(v.path(""))
	v.sync()
	for _, allow := range []bool{true, false} {
		if err := v.answer(allow); err != nil {
			t.Fatal(err)
		}
	}
	if q := v.question(); q != (Asked{}) {
		t.Fatalf("still asked %+v", q)
	}
	v.sync()
	v.all("refused")
}

// A workspace synced before its folder was recorded: any missing item waits, until a pass has
// found every one, or the user has answered. From then on a small delete goes.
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
			v.all("not recorded yet")
			if n := held(v); empty && n != 7 || !empty && n != 1 {
				t.Fatalf("%d held", n)
			}
			if empty {
				return
			}
			if err := v.answer(true); err != nil {
				t.Fatal(err)
			}
			v.sync()
			v.sync()
			os.Remove(v.path("d.txt"))
			v.sync()
			if got := v.r.Paths(t, v.ws); len(got) != 3 || held(v) != 0 {
				t.Fatalf("the server has %v, %d held", got, held(v))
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
	if err := v.e.DB.Ask(v.ws, "q", "", []string{"x"}); err != nil {
		t.Fatal(err)
	}
	if err := v.e.Choose(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got := v.e.DB.Get(folderKey(v.ws)); got != "" {
		t.Fatalf("%q left after an unchoose", got)
	}
	var left int
	if err := v.e.DB.db.QueryRow(`SELECT (SELECT count(*) FROM questions)+(SELECT count(*) FROM question_items)`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d records of its question left (%v)", left, err)
	}
}

// numbered is n files, f00.txt and on.
func numbered(n int) map[string]string {
	files := map[string]string{}
	for i := range n {
		files[fmt.Sprintf("f%02d.txt", i)] = "x"
	}
	return files
}

func (v *env) removeNumbered(from, to int) {
	for i := from; i < to; i++ {
		os.Remove(v.path(fmt.Sprintf("f%02d.txt", i)))
	}
}

// copyOf makes a copy of the workspace folder, without the files left out.
func (v *env) copyOf(to string, without ...string) {
	v.t.Helper()
	if err := os.CopyFS(to, os.DirFS(v.path(""))); err != nil {
		v.t.Fatal(err)
	}
	for _, p := range without {
		if err := os.Remove(filepath.Join(to, filepath.FromSlash(p))); err != nil {
			v.t.Fatal(err)
		}
	}
}

// A folder is recorded only when it is the one in which every item was found: not one that
// another folder, with all of them, stood in for while the scan ran.
func TestFolderThatStoodInForTheScanIsNotRecorded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps a folder being read in its place")
	}
	for _, tc := range []struct {
		dir, first, last, lacks string
		stays                   bool // the stand-in is still there at the end
	}{
		{"", "/Docs", "/d.txt", "b.txt", false},
		{"", "/Docs", "", "b.txt", true},
		{"a", "/a", "/a/2.txt", "1.txt", false},
	} {
		t.Run(fmt.Sprintf("dir=%q stays=%v", tc.dir, tc.stays), func(t *testing.T) {
			v := setup(t, fewFiles)
			whole, partial := v.root+"-whole", v.root+"-partial"
			v.copyOf(partial, "b.txt")
			if tc.dir != "" {
				os.RemoveAll(partial)
				if err := os.CopyFS(partial, os.DirFS(v.path(tc.dir))); err != nil {
					t.Fatal(err)
				}
				os.Remove(filepath.Join(partial, tc.lacks))
			}
			at := v.path(tc.dir)
			rename(t, at, whole)
			rename(t, partial, at)
			testInScan = func(p string) {
				p = filepath.ToSlash(p)
				if _, err := os.Lstat(whole); err == nil && strings.HasSuffix(p, tc.first) {
					rename(t, at, partial)
					rename(t, whole, at)
				} else if tc.last != "" && strings.HasSuffix(p, tc.last) {
					rename(t, at, whole)
					rename(t, partial, at)
				}
			}
			t.Cleanup(func() { testInScan = nil })
			v.e.Sync(context.Background())
			v.all("after the scan of the stand-in")
			testInScan = nil
			if tc.stays { // what the scan began in comes back after it
				rename(t, at, whole)
				rename(t, partial, at)
			}
			v.sync()
			v.all("in the folder that lacks a file")
			if held(v) != 1 {
				t.Fatalf("%d held, want 1", held(v))
			}
		})
	}
}

// A confirmation is for the files the user was shown: more went missing before the click, so
// it is refused and asked anew.
func TestAnswerToAnOlderQuestionIsRefused(t *testing.T) {
	v := setup(t, numbered(30))
	v.removeNumbered(0, 25)
	v.sync()
	old := v.question().ID
	v.removeNumbered(25, 28)
	v.sync()
	v.write("f00.txt", "x")
	v.sync()
	if items, err := v.e.DB.AskedItems(v.ws); err != nil || len(items) != 27 {
		t.Fatalf("asked about %d items, want 27 (%v)", len(items), err)
	}
	if q := v.question().ID; q == old || held(v) != 27 {
		t.Fatalf("question %q after %q, %d held", q, old, held(v))
	}
	for _, id := range []string{old, ""} {
		if err := v.e.ConfirmDeletes(v.ws, id, true); err == nil {
			t.Fatalf("the answer to %q was taken", id)
		}
	}
	v.sync()
	if n := len(v.r.Paths(t, v.ws)); n != 30 || held(v) != 27 {
		t.Fatalf("the server has %d files, %d held", n, held(v))
	}
	if err := v.answer(true); err != nil {
		t.Fatal(err)
	}
	v.sync()
	if n := len(v.r.Paths(t, v.ws)); n != 3 || held(v) != 0 || v.question() != (Asked{}) {
		t.Fatalf("the server has %d files, %d held, asked %+v", n, held(v), v.question())
	}
}

// A confirmation is for those files, not for as many others: what else is missing is judged as
// if there were none.
func TestConfirmationIsForThoseFiles(t *testing.T) {
	confirmed := func(t *testing.T, n, missing int) *env {
		v := setup(t, numbered(n))
		v.copyOf(v.root + "-copy")
		v.removeNumbered(0, missing)
		v.sync()
		if err := v.answer(true); err != nil {
			t.Fatal(err)
		}
		return v
	}
	t.Run("five others in another folder", func(t *testing.T) {
		v := confirmed(t, 30, 25)
		os.RemoveAll(v.path(""))
		rename(t, v.root+"-copy", v.path(""))
		v.removeNumbered(25, 30)
		v.sync()
		if n := len(v.r.Paths(t, v.ws)); n != 30 || held(v) != 5 {
			t.Fatalf("the server has %d files, %d held; want 30 and 5", n, held(v))
		}
	})
	t.Run("the same in another folder", func(t *testing.T) {
		v := confirmed(t, 30, 25)
		os.RemoveAll(v.path(""))
		rename(t, v.root+"-copy", v.path(""))
		v.removeNumbered(0, 25)
		v.sync()
		if n := len(v.r.Paths(t, v.ws)); n != 30 || held(v) != 25 {
			t.Fatalf("the server has %d files, %d held; want 30 and 25", n, held(v))
		}
	})
	t.Run("many others in the same folder", func(t *testing.T) {
		v := confirmed(t, 60, 31)
		if err := os.CopyFS(v.path("back"), os.DirFS(v.root+"-copy")); err != nil {
			t.Fatal(err)
		}
		for i := range 28 {
			rename(t, v.path(fmt.Sprintf("back/f%02d.txt", i)), v.path(fmt.Sprintf("f%02d.txt", i)))
		}
		os.RemoveAll(v.path("back"))
		v.removeNumbered(31, 60) // 29 of the 57 it was not confirmed for
		v.sync()
		if n := len(v.r.Paths(t, v.ws)); n != 60 || held(v) != 32 {
			t.Fatalf("the server has %d files, %d held; want 60 and 32", n, held(v))
		}
	})
	t.Run("one other", func(t *testing.T) { // an ordinary delete, which needs no question
		v := confirmed(t, 30, 25)
		v.removeNumbered(25, 26)
		v.sync()
		if n := len(v.r.Paths(t, v.ws)); n != 4 || held(v) != 0 {
			t.Fatalf("the server has %d files, %d held; want 4 and 0", n, held(v))
		}
	})
}

// pushAfter pulls, lets change happen on the server, then pushes.
func (v *env) pushAfter(change func()) {
	v.t.Helper()
	ctx := context.Background()
	list, err := v.e.API.Workspaces(ctx)
	if err != nil {
		v.t.Fatal(err)
	}
	w, _ := v.e.workspace(v.ws)
	if err := v.e.pull(ctx, w, list[0].Head); err != nil {
		v.t.Fatal(err)
	}
	change()
	w, _ = v.e.workspace(v.ws)
	if err := v.e.push(ctx, w); err != nil {
		v.t.Fatal(err)
	}
}

// Confirmed deletes that need several passes finish without a new question. If the workspace
// folder is replaced in between, what is missing from the new one stays on the server.
func TestConfirmedDeletesOverSeveralPasses(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		t.Run(fmt.Sprintf("replaced=%v", replaced), func(t *testing.T) {
			files := numbered(30)
			files["x/1.txt"], files["x/2.txt"] = "1", "2"
			v := setup(t, files)
			v.removeNumbered(0, 25)
			os.RemoveAll(v.path("x"))
			v.sync()
			if err := v.answer(true); err != nil {
				t.Fatal(err)
			}
			v.pushAfter(func() { v.r.Put(t, v.ws, "x/new.txt", []byte("new")) })
			if got := v.r.Paths(t, v.ws); len(got) != 8 || !v.question().Allowed {
				t.Fatalf("after the first pass: the server has %v, %+v", got, v.question())
			}
			want := []string{"f25.txt", "f26.txt", "f27.txt", "f28.txt", "f29.txt", "x/new.txt"}
			if replaced {
				rename(t, v.path(""), v.root+"-disk")
				mkdir(t, v.path(""))
				want = append(want[:5], "x/1.txt", "x/2.txt", "x/new.txt")
			}
			for range 3 {
				v.sync()
			}
			got := v.r.Paths(t, v.ws)
			slices.Sort(got)
			if !slices.Equal(got, want) || (held(v) > 0) != replaced || v.question().Allowed {
				t.Fatalf("the server has %v, %d held, asked %+v", got, held(v), v.question())
			}
		})
	}
}

// A pull that writes into the empty folder left in a synced one's place, by a change or a whole
// snapshot, does not make it the synced one: its older files wait for the user.
func TestPullIntoAReplacedFolderInside(t *testing.T) {
	for _, snapshot := range []bool{false, true} {
		t.Run(fmt.Sprintf("snapshot=%v", snapshot), func(t *testing.T) {
			v := setup(t, fewFiles)
			disk := v.root + "-disk"
			rename(t, v.path("a"), disk)
			mkdir(t, v.path("a"))
			v.r.Put(t, v.ws, "a/new.txt", []byte("new"))
			if snapshot { // it lists the folder too
				w, _ := v.e.workspace(v.ws)
				items, _ := v.e.DB.Items(v.ws)
				i := slices.IndexFunc(items, func(it Item) bool { return it.Path == "a" })
				if err := v.e.upsertFolder(w, api.Folder{ID: items[i].ID, Workspace: v.ws, Name: "a"}); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				v.sync()
				v.all("in the replaced folder")
				if held(v) != 2 || v.read("a/new.txt") != "new" {
					t.Fatalf("%d held, want 2", held(v))
				}
			}
			if err := v.answer(true); err != nil {
				t.Fatal(err)
			}
			v.sync()
			if got := v.r.Paths(t, v.ws); slices.Contains(got, "a/1.txt") || !slices.Contains(got, "a/new.txt") || held(v) != 0 {
				t.Fatalf("confirmed: the server has %v, %d held", got, held(v))
			}
		})
	}
}

// A folder deleted here that a pull makes again was deleted all the same: no question.
func TestFolderDeletedHereAndMadeAgainByAPull(t *testing.T) {
	for _, folder := range []bool{false, true} { // by a new file in it, or by itself
		t.Run(fmt.Sprintf("folder=%v", folder), func(t *testing.T) {
			v := setup(t, fewFiles)
			os.RemoveAll(v.path("a"))
			if folder {
				w, _ := v.e.workspace(v.ws)
				items, _ := v.e.DB.Items(v.ws)
				i := slices.IndexFunc(items, func(it Item) bool { return it.Path == "a" })
				if err := v.e.upsertFolder(w, api.Folder{ID: items[i].ID, Workspace: v.ws, Name: "a"}); err != nil {
					t.Fatal(err)
				}
			}
			v.r.Put(t, v.ws, "a/new.txt", []byte("new"))
			v.sync()
			if got := v.r.Paths(t, v.ws); slices.Contains(got, "a/1.txt") || !slices.Contains(got, "a/new.txt") || held(v) != 0 {
				t.Fatalf("the server has %v, %d held", got, held(v))
			}
		})
	}
}

// On a disk without folder IDs every delete is asked about, and goes once confirmed.
func TestDiskWithoutFolderIDs(t *testing.T) {
	v := setup(t, fewFiles)
	named := folderID
	folderID = func(string, fs.FileInfo) string { return "" }
	t.Cleanup(func() { folderID = named })
	for i, p := range []string{"b.txt", "d.txt"} {
		os.Remove(v.path(p))
		v.sync()
		if n := len(v.r.Paths(t, v.ws)); n != 5-i || held(v) != 1 {
			t.Fatalf("the server has %d files, %d held", n, held(v))
		}
		if err := v.answer(true); err != nil {
			t.Fatal(err)
		}
		v.sync()
		if n := len(v.r.Paths(t, v.ws)); n != 4-i || held(v) != 0 {
			t.Fatalf("confirmed: the server has %d files, %d held", n, held(v))
		}
	}
}

// The workspace folder is looked at before each delete is sent, not once for all of them.
func TestFolderGoesWhileDeletesAreSent(t *testing.T) {
	for _, gone := range []bool{false, true} { // the whole folder was missing, and comes back
		t.Run(fmt.Sprintf("gone=%v", gone), func(t *testing.T) {
			v := setup(t, fewFiles)
			disk := v.root + "-disk"
			if gone {
				rename(t, v.path(""), disk)
				v.sync()
				if err := v.answer(true); err != nil {
					t.Fatal(err)
				}
			} else {
				os.Remove(v.path("b.txt"))
				os.Remove(v.path("d.txt"))
			}
			sent := 0
			v.front(func(_ http.ResponseWriter, r *http.Request) bool {
				if strings.HasSuffix(r.URL.Path, "/trash") {
					if sent++; sent == 1 && gone {
						rename(t, disk, v.path(""))
					} else if sent == 1 {
						rename(t, v.path(""), disk)
					}
				}
				return false
			})
			w, _ := v.e.workspace(v.ws)
			if gone { // as when it goes after the pull
				if err := v.e.deletes(context.Background(), w, nil, true, &waits{}); err != nil {
					t.Fatal(err)
				}
			} else if err := v.e.push(context.Background(), w); err == nil {
				t.Fatal("the push reports nothing")
			}
			if sent != 1 {
				t.Fatalf("%d deletes sent, want 1", sent)
			}
		})
	}
}

// A folder is another one when its ID or the time it was made differs; a time that is not
// known says nothing.
func TestOtherFolder(t *testing.T) {
	for _, tc := range []struct {
		inode       uint64
		made        int64
		id          uint64
		born        int64
		want        bool
		description string
	}{
		{7, 5, 7, 5, false, "the same"},
		{7, 5, 8, 5, true, "another ID"},
		{7, 5, 7, 6, true, "made at another time"},
		{7, 0, 7, 6, false, "time not recorded"},
		{7, 5, 7, 0, false, "time not known now"},
		{7, 5, 0, 0, true, "ID not known now"},
		{0, 0, 7, 5, false, "not recorded"},
	} {
		if got := otherFolder(Item{LocalInode: tc.inode, LocalCtime: tc.made}, tc.id, tc.born); got != tc.want {
			t.Errorf("%s: %v", tc.description, got)
		}
	}
}

// A confirmation from an older release was for any delete: it is asked again. That release
// asks again too if this one was answered.
func TestConfirmationOfAnotherRelease(t *testing.T) {
	v := setup(t, numbered(30))
	v.removeNumbered(0, 25)
	if _, err := v.e.DB.db.Exec(`UPDATE workspaces SET deletes=25,allow_deletes=1`); err != nil {
		t.Fatal(err)
	}
	v.sync()
	if n := len(v.r.Paths(t, v.ws)); n != 30 || held(v) != 25 || v.question().ID == "" {
		t.Fatalf("the server has %d files, %d held, asked %+v", n, held(v), v.question())
	}
	if err := v.answer(true); err != nil {
		t.Fatal(err)
	}
	var old int
	if err := v.e.DB.db.QueryRow(`SELECT allow_deletes FROM workspaces`).Scan(&old); err != nil || old != 0 {
		t.Fatalf("an older release reads %d (%v)", old, err)
	}
}

// A new folder that got the ID of one just deleted (ext4 gives it out again at once) is not
// that folder moved.
func TestFolderWithAReusedIDIsNotAMove(t *testing.T) {
	v := setup(t, fewFiles)
	w, _ := v.e.workspace(v.ws)
	a, _ := v.e.DB.ItemAt(v.ws, "a")
	os.RemoveAll(v.path("a"))
	mkdir(t, v.path("new"))
	fi, err := os.Lstat(v.path("new"))
	if err != nil {
		t.Fatal(err)
	}
	a.LocalInode, a.LocalCtime = inode(v.path("new"), fi), 1
	if err := v.e.DB.PutItem(*a); err != nil {
		t.Fatal(err)
	}
	v.sync()
	it, _ := v.e.DB.ItemAt(w.ID, "new")
	if got := v.r.Paths(t, v.ws); len(got) != 3 || held(v) != 0 || it == nil || it.ID == a.ID && birth(v.path("new"), fi) != 0 {
		t.Fatalf("the server has %v, %d held, new is %+v", got, held(v), it)
	}
}
