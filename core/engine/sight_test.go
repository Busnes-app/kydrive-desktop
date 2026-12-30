package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-desktop/core/api"
	"github.com/Busnes-app/kydrive-desktop/core/brand"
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
	if held(v) != 2 || v.remote("a/1.txt") != "1" { // one missing, one changed
		t.Fatalf("%d held, want 2; a/1.txt is %q", held(v), v.remote("a/1.txt"))
	}
	if err := v.answer(true); err != nil {
		t.Fatal(err)
	}
	v.sync()
	if v.remote("a/1.txt") != "1 again" {
		t.Fatal("the confirmed file was not sent")
	}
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
	see := v.e.sight(ws[0], v.e.DB.Get(folderKey(v.ws)), items, nil)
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
	see = v.e.sight(ws[0], v.e.DB.Get(folderKey(v.ws)), items, nil)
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

// Nor is a folder recorded for the first time while an item missing from it waits.
func TestFolderIsNotRecordedWhileAnItemWaits(t *testing.T) {
	v := setup(t, fewFiles)
	if err := v.e.DB.Set(folderKey(v.ws), ""); err != nil {
		t.Fatal(err)
	}
	b, err := v.e.DB.ItemAt(v.ws, "b.txt")
	if err != nil || b == nil {
		t.Fatalf("%v %v", b, err)
	}
	b.HeadBack = true
	if err := v.e.DB.PutItem(*b); err != nil {
		t.Fatal(err)
	}
	os.Remove(v.path("b.txt"))
	w, _ := v.e.workspace(v.ws)
	if err := v.e.push(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	if id := v.e.DB.Get(folderKey(v.ws)); id != "" {
		t.Fatalf("recorded %s", id)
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
	if err := v.e.DB.Ask(v.ws, "q", "", "", map[string]string{"x": ""}); err != nil {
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

// On a disk without folder IDs every delete is asked about, and goes once confirmed. Edits go.
func TestDiskWithoutFolderIDs(t *testing.T) {
	v := setup(t, fewFiles)
	named := folderID
	folderID = func(uint64, int64) string { return "" }
	t.Cleanup(func() { folderID = named })
	for i, p := range []string{"b.txt", "d.txt"} {
		os.Remove(v.path(p))
		v.write("c/3.txt", "edited, "+p+" gone")
		v.sync()
		if n := len(v.r.Paths(t, v.ws)); n != 5-i || held(v) != 1 {
			t.Fatalf("the server has %d files, %d held", n, held(v))
		}
		if v.remote("c/3.txt") != "edited, "+p+" gone" {
			t.Fatal("an edit waits too")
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

// swapped puts another folder, with files, in the place of the one at rel, which it returns.
func (v *env) swapped(rel string, files map[string]string) string {
	v.t.Helper()
	synced := v.root + "-synced"
	rename(v.t, v.path(rel), synced)
	mkdir(v.t, v.path(rel))
	for p, data := range files {
		v.write(filepath.Join(rel, p), data)
	}
	return synced
}

// told is how many messages to the user have text in them.
func (v *env) told(text string) (n int) {
	v.t.Helper()
	all, err := v.e.DB.Activity(0)
	if err != nil {
		v.t.Fatal(err)
	}
	for _, a := range all {
		if strings.Contains(a.Message, text) {
			n++
		}
	}
	return n
}

// server fails unless the server has exactly these files.
func (v *env) server(when string, want map[string]string) {
	v.t.Helper()
	got := map[string]string{}
	for _, p := range v.r.Paths(v.t, v.ws) {
		got[p] = v.remote(p)
	}
	if !maps.Equal(got, want) {
		v.t.Fatalf("%s: the server has %v, want %v", when, got, want)
	}
}

// with is files with more, from pairs of path and content; "-" takes one out.
func with(files map[string]string, more ...string) map[string]string {
	out := maps.Clone(files)
	for i := 0; i < len(more); i += 2 {
		if out[more[i]] = more[i+1]; more[i+1] == "-" {
			delete(out, more[i])
		}
	}
	return out
}

// Nothing in a folder that is not the synced one is sent until the user has answered: no new
// version, new file, new folder or move into it or out of it. The rest of the workspace syncs.
func TestNothingIsSentFromAReplacedFolder(t *testing.T) {
	for _, dir := range []string{"a", ""} {
		for _, answer := range []string{"yes", "no", "back"} {
			t.Run(fmt.Sprintf("dir=%q answer=%s", dir, answer), func(t *testing.T) {
				v := setup(t, fewFiles)
				in := func(p string) string { return strings.TrimPrefix(dir+"/"+p, "/") }
				one, at := "1.txt", "a/1.txt"
				files := map[string]string{"new.txt": "of another folder", "more/x.txt": "x"}
				if dir == "" {
					one = "a/1.txt"
					files["b.txt"], files["c/3.txt"], files["a/2.txt"], files["d.txt"] = "b", "3", "2", "d"
				} else {
					files["2.txt"] = "2"
				}
				files[one] = "older content"
				synced := v.swapped(dir, files)
				if dir != "" {
					rename(t, v.path("d.txt"), v.path("a/moved in.txt"))
					v.write("b.txt", "an ordinary edit")
				}
				want := maps.Clone(fewFiles)
				if dir != "" {
					want["b.txt"] = "an ordinary edit"
				}
				for range 3 {
					v.sync()
					v.server("before the answer", want)
				}
				if n := v.told("Confirm only"); n != 1 {
					t.Fatalf("told %d times", n)
				}
				if held(v) != 1 || !strings.Contains(v.question().Folders, `"`+dir+`":`) {
					t.Fatalf("%d held, want 1; %+v", held(v), v.question())
				}
				switch answer {
				case "back":
					if dir != "" {
						rename(t, v.path("a/moved in.txt"), v.path("d.txt"))
					}
					os.RemoveAll(v.path(dir))
					rename(t, synced, v.path(dir))
					v.sync()
					v.server("once back", want)
				case "yes":
					if err := v.answer(true); err != nil {
						t.Fatal(err)
					}
					v.sync()
					want = with(want, at, "older content", in("new.txt"), "of another folder", in("more/x.txt"), "x")
					if dir != "" {
						want = with(want, "d.txt", "-", "a/moved in.txt", "d")
					}
					v.server("confirmed", want)
				case "no":
					if err := v.answer(false); err != nil {
						t.Fatal(err)
					}
					for range 4 {
						v.sync()
					}
					if v.read(at) != "1" || v.remote(at) != "1" {
						t.Fatalf("a/1.txt is %q here, %q there", v.read(at), v.remote(at))
					}
					copies := 0
					for _, p := range v.r.Paths(t, v.ws) {
						if strings.HasPrefix(p, "a/1 (conflict") && v.remote(p) == "older content" {
							copies++
						}
					}
					if copies != 1 || v.remote(in("new.txt")) != "of another folder" {
						t.Fatalf("the server has %v", v.r.Paths(t, v.ws))
					}
				}
				if held(v) != 0 || v.question() != (Asked{}) {
					t.Fatalf("%d still held, %+v", held(v), v.question())
				}
				// The folder there is the synced one now.
				v.write(at, "edited later")
				v.sync()
				if v.remote(at) != "edited later" || held(v) != 0 {
					t.Fatalf("a later edit: %q, %d held", v.remote(at), held(v))
				}
			})
		}
	}
}

// What was in a replaced folder and is now elsewhere is not moved on the server either.
func TestMoveOutOfAReplacedFolderWaits(t *testing.T) {
	v := setup(t, fewFiles)
	synced := v.swapped("a", map[string]string{"2.txt": "2"})
	rename(t, filepath.Join(synced, "1.txt"), v.path("out.txt"))
	for range 2 {
		v.sync()
		v.server("before the answer", fewFiles)
		if held(v) != 1 {
			t.Fatalf("%d held, want 1", held(v))
		}
	}
	if err := v.answer(true); err != nil {
		t.Fatal(err)
	}
	v.sync()
	v.server("confirmed", with(fewFiles, "a/1.txt", "-", "out.txt", "1"))
}

// An app that saves a document as a new folder: asked, and sent whole once confirmed. A copy of
// a folder with the same content is not asked about, and what is new in it goes.
func TestDocumentSavedAsANewFolder(t *testing.T) {
	doc := map[string]string{"doc/text": "one", "doc/image": "i", "doc/old": "o"}
	v := setup(t, doc)
	v.swapped("doc", map[string]string{"text": "two", "image": "i", "new": "n"})
	v.sync()
	v.server("saved", doc)
	if held(v) != 2 {
		t.Fatalf("%d held, want 2", held(v))
	}
	if err := v.answer(true); err != nil {
		t.Fatal(err)
	}
	v.sync()
	want := map[string]string{"doc/text": "two", "doc/image": "i", "doc/new": "n"}
	v.server("confirmed", want)
	v.write("doc/text", "three") // it is the synced one at once
	v.sync()
	want["doc/text"] = "three"
	if v.server("edited after", want); held(v) != 0 {
		t.Fatalf("%d held", held(v))
	}

	os.RemoveAll(v.root + "-synced")
	v.swapped("doc", map[string]string{"text": "three", "image": "i", "new": "n", "newer": "nn"})
	v.sync()
	v.server("a copy", with(want, "doc/newer", "nn"))
	if held(v) != 0 {
		t.Fatalf("%d held", held(v))
	}
}

// A file still being written in a replaced folder is not asked about yet, nor sent.
func TestReplacedFolderBeingWritten(t *testing.T) {
	v := setup(t, fewFiles)
	v.swapped("a", map[string]string{"1.txt": "half", "2.txt": "2"})
	v.e.Settle = time.Hour
	v.sync()
	if v.server("being written", fewFiles); held(v) != 0 || !v.e.Unsettled {
		t.Fatalf("%d held, unsettled %v", held(v), v.e.Unsettled)
	}
	v.e.Settle = 0
	v.sync()
	if v.server("written", fewFiles); held(v) != 1 {
		t.Fatalf("%d held, want 1", held(v))
	}
}

// A confirmation does not cover what was still being written, or waited for something else, when
// it was asked for: the folder is not the synced one, and the answer stays, until that is known.
// What then differs is asked about, also by a core started in between.
func TestConfirmedFolderWithAnItemNotAssessed(t *testing.T) {
	for _, c := range []struct{ dir, gone, file string }{{"a", "a/1.txt", "a/2.txt"}, {"", "a/1.txt", "a/2.txt"}, {"", "b.txt", "d.txt"}} {
		for _, wait := range []string{"written", "head", "held"} {
			for _, restart := range []bool{false, true} {
				for _, same := range []bool{false, true} {
					t.Run(fmt.Sprintf("dir=%q/%s/%s/restart=%v/same=%v", c.dir, path.Base(c.file), wait, restart, same), func(t *testing.T) {
						v := setup(t, fewFiles)
						files := with(fewFiles, c.gone, "-", c.file, "older")
						if c.dir == "a" {
							files = map[string]string{"2.txt": files[c.file]}
						}
						v.swapped(c.dir, files)
						known := v.notAssessed(c.file, wait)
						push := func(when string) {
							t.Helper()
							if restart {
								v.reopen()
								v.check()
							}
							w, err := v.e.workspace(v.ws)
							if err == nil {
								err = v.e.push(context.Background(), w)
							}
							if err != nil {
								t.Fatalf("%s: %v", when, err)
							}
						}
						push("asked")
						if v.server("asked", fewFiles); held(v) != 1 {
							t.Fatalf("%d held, want %s", held(v), c.gone)
						}
						if err := v.answer(true); err != nil {
							t.Fatal(err)
						}
						left := with(fewFiles, c.gone, "-")
						for range 2 {
							push("confirmed")
							v.server("confirmed", left)
							if held(v) != 0 || !v.question().Allowed {
								t.Fatalf("%d held, asked %+v", held(v), v.question())
							}
						}
						if v.told("changed after you were asked") != 0 {
							t.Fatal("it is said to have been in the question")
						}
						known()
						if same {
							v.write(c.file, fewFiles[c.file])
						}
						push("known")
						v.server("known", left)
						if same {
							if q := v.question(); held(v) != 0 || q.ID != "" {
								t.Fatalf("the same content: %d held, asked %+v", held(v), q)
							}
							v.write(c.file, "edited")
							push("edited")
							v.server("edited, in what is the synced folder now", with(left, c.file, "edited"))
							return
						}
						if q := v.question(); held(v) != 1 || q.Allowed {
							t.Fatalf("what differs is not asked about: %d held, asked %+v", held(v), q)
						}
						if err := v.answer(true); err != nil {
							t.Fatal(err)
						}
						push("confirmed again")
						v.server("confirmed again", with(left, c.file, "older"))
						if q := v.question(); held(v) != 0 || q.ID != "" {
							t.Fatalf("%d held, asked %+v", held(v), q)
						}
					})
				}
			}
		}
	}
}

// notAssessed makes the synced file at rel one of which a push cannot tell whether it is the
// same, until the function it returns is called: "written" to right now, waiting for the server
// ("head", Item.HeadBack), or with a second copy of it aside ("held").
func (v *env) notAssessed(rel, why string) func() {
	v.t.Helper()
	switch why {
	case "written":
		v.e.Settle = time.Hour
		return func() { v.e.Settle = 0 }
	case "head":
		set := func(back bool) {
			it, err := v.e.DB.ItemAt(v.ws, rel)
			if err != nil || it == nil {
				v.t.Fatalf("%v %v", it, err)
			}
			it.HeadBack = back
			if err := v.e.DB.PutItem(*it); err != nil {
				v.t.Fatal(err)
			}
		}
		set(true)
		return func() { set(false) }
	default:
		aside := path.Join(path.Dir(rel), asidePrefix+"1")
		v.write(aside, "second")
		if err := v.e.DB.Set(asideKey(v.ws, aside), rel); err != nil {
			v.t.Fatal(err)
		}
		return func() {
			if err := errors.Join(os.Remove(v.path(aside)), v.e.DB.Set(asideKey(v.ws, aside), "")); err != nil {
				v.t.Fatal(err)
			}
		}
	}
}

// An open question is asked anew when it is about other items, as many or not, or another folder,
// and not because another file is being written.
func TestQuestionIsAskedAnewForOthers(t *testing.T) {
	const warning = "on this " + brand.Device
	v := setup(t, fewFiles)
	v.swapped("a", map[string]string{"2.txt": "2"})
	v.sync()
	first, warned := v.question().ID, v.told(warning)
	v.e.Settle = time.Hour
	v.write("a/2.txt", "being written")
	v.sync()
	if v.question().ID != first || v.told(warning) != warned || warned != 1 {
		t.Fatalf("asked %+v after %q, told %d times", v.question(), first, v.told(warning))
	}
	v.e.Settle = 0
	v.write("a/1.txt", "1")
	v.sync()
	if v.question().ID == first || held(v) != 1 || v.told(warning) != warned+1 {
		t.Fatalf("%d held, asked %+v after %q", held(v), v.question(), first)
	}

	v = setup(t, fewFiles) // the synced folder is not known, so nothing says that it was replaced
	if err := v.e.DB.Set(folderKey(v.ws), ""); err != nil {
		t.Fatal(err)
	}
	v.copyOf(v.root+"-copy", "d.txt")
	os.Remove(v.path("d.txt"))
	v.sync()
	first = v.question().ID
	rename(t, v.path(""), v.root+"-disk")
	rename(t, v.root+"-copy", v.path(""))
	v.sync()
	if q := v.question(); held(v) != 1 || q.ID == first {
		t.Fatalf("%d held, asked %+v after %q", held(v), q, first)
	}
}

// Nor does it cover what changed in the folder after it: all of it is asked about anew.
func TestConfirmedFolderWithALaterChange(t *testing.T) {
	v := setup(t, fewFiles)
	v.swapped("a", map[string]string{"2.txt": "2"})
	v.sync()
	if err := v.answer(true); err != nil {
		t.Fatal(err)
	}
	v.write("a/2.txt", "later")
	v.sync()
	if v.server("changed later", fewFiles); held(v) != 2 || v.question().Allowed {
		t.Fatalf("%d held, asked %+v", held(v), v.question())
	}
	if err := v.answer(true); err != nil {
		t.Fatal(err)
	}
	v.sync()
	if v.server("confirmed", with(fewFiles, "a/1.txt", "-", "a/2.txt", "later")); held(v) != 0 || v.question().ID != "" {
		t.Fatalf("%d held, asked %+v", held(v), v.question())
	}
}

// Only an answer stays for such an item: a question without one ends when nothing it named is
// missing any more.
func TestQuestionEndsWhileAnItemIsNotAssessed(t *testing.T) {
	v := setup(t, fewFiles)
	v.swapped("a", map[string]string{"2.txt": "older"})
	v.e.Settle = time.Hour
	v.sync()
	if held(v) != 1 {
		t.Fatalf("%d held, want a/1.txt", held(v))
	}
	v.write("a/1.txt", "1")
	v.sync()
	if v.server("back", fewFiles); held(v) != 0 || v.question().ID != "" {
		t.Fatalf("%d held, asked %+v", held(v), v.question())
	}
	os.Remove(v.path("a/1.txt"))
	v.sync()
	if err := v.answer(true); err != nil {
		t.Fatal(err)
	}
	v.write("a/1.txt", "1")
	v.sync()
	if v.server("back after the answer", fewFiles); held(v) != 0 || !v.question().Allowed {
		t.Fatalf("%d held, asked %+v", held(v), v.question())
	}
}

// What settles while a push runs is judged by the next one.
func TestConfirmedFolderWithAnItemSettlingDuringThePush(t *testing.T) {
	v := setup(t, fewFiles)
	v.swapped("a", map[string]string{"0.txt": "new", "2.txt": "older"})
	v.e.Settle = time.Hour
	v.sync()
	if err := v.answer(true); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(v.path("a/0.txt"), old, old); err != nil {
		t.Fatal(err)
	}
	left := with(fewFiles, "a/1.txt", "-", "a/0.txt", "new")
	v.front(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet {
			v.e.Settle = 0
		}
		return false
	})
	w, _ := v.e.workspace(v.ws)
	if err := v.e.push(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	v.server("settled meanwhile", left)
	v.sync()
	if v.server("asked", left); held(v) != 1 || v.question().Allowed {
		t.Fatalf("%d held, asked %+v", held(v), v.question())
	}
}

// What someone else changed in a folder after its deletion was confirmed is brought here, and
// the folder stays on the server; the rest of the answer holds.
func TestChangeInAFolderAfterItsDeletionWasConfirmed(t *testing.T) {
	for name, c := range map[string]struct {
		change func(v *env)
		want   map[string]string
	}{
		"edited": {func(v *env) { v.r.Put(v.t, v.ws, "a/1.txt", []byte("newer")) }, map[string]string{"a/1.txt": "newer"}},
		"added":  {func(v *env) { v.r.Put(v.t, v.ws, "a/new.txt", []byte("new")) }, map[string]string{"a/new.txt": "new"}},
	} {
		t.Run(name, func(t *testing.T) {
			v := setup(t, fewFiles)
			os.RemoveAll(v.path(""))
			v.sync()
			if err := v.answer(true); err != nil {
				t.Fatal(err)
			}
			c.change(v)
			for range 3 {
				v.sync()
				for rel, data := range c.want {
					if got := v.remote(rel); got != data {
						t.Fatalf("%s on the server is %q", rel, got)
					}
					if got := v.read(rel); got != data {
						t.Fatalf("%s here is %q", rel, got)
					}
				}
			}
			if _, ok := v.r.Read(t, v.ws, "b.txt"); ok {
				t.Fatal("b.txt, confirmed and unchanged, is still on the server")
			}
		})
	}
}

// The answer about a missing workspace folder is for the one the pass makes, not for another
// that takes its place right then, such as the mount point of a disk.
func TestAnotherFolderTakesThePlaceOfTheOneMade(t *testing.T) {
	v := setup(t, fewFiles)
	rename(t, v.path(""), v.root+"-disk")
	v.sync()
	if err := v.answer(true); err != nil {
		t.Fatal(err)
	}
	testMade = func() {
		testMade = nil
		rename(t, v.path(""), v.root+"-made")
		mkdir(t, v.path(""))
	}
	t.Cleanup(func() { testMade = nil })
	for range 2 {
		v.sync()
		if v.server("another folder", fewFiles); held(v) != 7 || v.question().Allowed || testMade != nil {
			t.Fatalf("%d held, asked %+v", held(v), v.question())
		}
	}
	os.Remove(v.path(""))
	rename(t, v.root+"-disk", v.path(""))
	v.sync()
	if v.server("back", fewFiles); held(v) != 0 {
		t.Fatalf("%d held once the folder is back", held(v))
	}
}

// A folder made for confirmed deletes takes no place that is taken, and leaves nothing beside it.
// Where the disk cannot tell it from another, the user is asked once more.
func TestFolderMadeForConfirmedDeletes(t *testing.T) {
	for _, disk := range []string{"ordinary", "no IDs", "taken"} {
		t.Run(disk, func(t *testing.T) {
			v := setup(t, fewFiles)
			os.RemoveAll(v.path(""))
			v.sync()
			if err := v.answer(true); err != nil {
				t.Fatal(err)
			}
			mkdir(t, filepath.Join(v.root, madePrefix+"crash"))
			file := filepath.Join(v.root, madePrefix+"file") // not the app's: it makes only folders
			if err := os.WriteFile(file, []byte("mine"), 0o600); err != nil {
				t.Fatal(err)
			}
			switch disk {
			case "no IDs":
				named := folderID
				folderID = func(uint64, int64) string { return "" }
				t.Cleanup(func() { folderID = named })
			case "taken":
				mkdir(t, v.path(""))
			}
			v.sync()
			if disk != "ordinary" {
				if v.server("asked once more", fewFiles); held(v) != 7 || v.question().Allowed {
					t.Fatalf("%d held, asked %+v", held(v), v.question())
				}
				if err := v.answer(true); err != nil {
					t.Fatal(err)
				}
				v.sync()
			}
			if v.server("confirmed", nil); held(v) != 0 || v.question().ID != "" {
				t.Fatalf("%d held, asked %+v", held(v), v.question())
			}
			left, err := filepath.Glob(filepath.Join(v.root, madePrefix+"*"))
			if err != nil || !slices.Equal(left, []string{file}) {
				t.Fatalf("left beside it: %v, %v", left, err)
			}
			v.write("one.txt", "1")
			v.sync()
			v.server("afterwards", map[string]string{"one.txt": "1"})
		})
	}
}

// A listing and the folder it is of come from the same folder, also when another takes its
// place in between.
func TestListingIsOfTheFolderItNames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps a folder being read in its place")
	}
	v := setup(t, fewFiles)
	w, _ := v.e.workspace(v.ws)
	items, _ := v.e.DB.Items(v.ws)
	see := v.e.sight(w, v.e.DB.Get(folderKey(v.ws)), items, nil)
	testInList = func(rel string) {
		if rel == "a" {
			testInList = nil
			v.swapped("a", nil)
		}
	}
	t.Cleanup(func() { testInList = nil })
	if gone, other, err := see.gone("a/1.txt"); gone || other || err != nil {
		t.Fatalf("gone %v, other %v, %v: the synced folder has it", gone, other, err)
	}
	see.lists = map[string]*folderList{}
	if gone, other, err := see.gone("a/1.txt"); !gone || !other || err != nil {
		t.Fatalf("gone %v, other %v, %v: another folder, without it", gone, other, err)
	}
}

// A folder that another takes the place of once the one above it is listed says nothing about
// what was in it, and is no failure: the next scan decides.
func TestFolderReplacedBeforeItsListing(t *testing.T) {
	v := setup(t, fewFiles)
	w, _ := v.e.workspace(v.ws)
	items, _ := v.e.DB.Items(v.ws)
	entries, err := v.e.scan(w)
	if err != nil {
		t.Fatal(err)
	}
	see := v.e.sight(w, v.e.DB.Get(folderKey(v.ws)), items, entries)
	if _, err := see.list(""); err != nil {
		t.Fatal(err)
	}
	v.swapped("a", nil)
	if gone, _, err := see.gone("a/1.txt"); gone || err != nil {
		t.Fatalf("gone %v, %v", gone, err)
	}
}

// The disk goes once its folder is listed: many files deleted before that are not asked about
// now, as the question would be about a folder that is not there.
func TestDiskPulledBeforeTheQuestion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps a folder being read in its place")
	}
	files := map[string]string{}
	for i := range 30 {
		files[fmt.Sprintf("f%02d.txt", i)] = "x"
	}
	v := setup(t, files)
	for i := range 25 {
		os.Remove(v.path(fmt.Sprintf("f%02d.txt", i)))
	}
	testInList = func(rel string) {
		if rel == "" {
			testInList = nil
			rename(t, v.path(""), v.root+"-disk")
		}
	}
	t.Cleanup(func() { testInList = nil })
	w, _ := v.e.workspace(v.ws)
	if err := v.e.push(context.Background(), w); !errors.Is(err, errAway) || held(v) != 0 || len(v.r.Paths(t, v.ws)) != 30 {
		t.Fatalf("push: %v, %d held, the server has %d files", err, held(v), len(v.r.Paths(t, v.ws)))
	}
}

// An answer is for the folders that were there when it was asked: another one in the place of
// the workspace folder or one in it, with the same files missing, is asked about anew. So is
// one put where the workspace folder was missing.
func TestAnswerIsForTheFoldersAsked(t *testing.T) {
	for _, dir := range []string{"a", "", "gone"} {
		for _, before := range []bool{false, true} { // the answer, or after it
			t.Run(fmt.Sprintf("dir=%q before=%v", dir, before), func(t *testing.T) {
				v := setup(t, fewFiles)
				if dir == "gone" {
					rename(t, v.path(""), v.root+"-synced")
				} else {
					v.swapped(dir, nil)
				}
				v.sync()
				asked := v.question()
				at := v.path(strings.TrimSuffix(dir, "gone"))
				if !before {
					if err := v.answer(true); err != nil {
						t.Fatal(err)
					}
				}
				if dir != "gone" {
					rename(t, at, v.root+"-first")
				}
				mkdir(t, at)
				if err := os.WriteFile(filepath.Join(at, "new.txt"), []byte("other"), 0o600); err != nil {
					t.Fatal(err)
				}
				v.sync()
				v.server("in another folder", fewFiles)
				if q := v.question(); q.ID == asked.ID || q.Allowed || held(v) == 0 {
					t.Fatalf("asked %+v after %+v, %d held", q, asked, held(v))
				}
				if err := v.e.ConfirmDeletes(v.ws, asked.ID, true); err == nil {
					t.Fatal("the answer to the first question was taken")
				}
			})
		}
	}
}

// The same while no folder is recorded yet, so none counts as replaced: the question is about
// the workspace folder it was asked in, and another one asks its own.
func TestAnswerBeforeTheFolderIsRecorded(t *testing.T) {
	v := setup(t, fewFiles)
	if err := v.e.DB.Set(folderKey(v.ws), ""); err != nil {
		t.Fatal(err)
	}
	os.Remove(v.path("b.txt"))
	v.sync()
	asked := v.question()
	if err := v.answer(true); err != nil {
		t.Fatal(err)
	}
	v.swapped("", with(fewFiles, "b.txt", "-"))
	v.sync()
	v.server("in another folder", fewFiles)
	if q := v.question(); q.ID == asked.ID || q.Allowed || held(v) != 1 {
		t.Fatalf("asked %+v after %+v, %d held", q, asked, held(v))
	}
}

// A folder replaced while changes are sent: what is read from then on is not of the synced
// folder, and is not sent.
func TestFolderReplacedWhileChangesAreSent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps a folder with an open file in its place")
	}
	for _, dir := range []string{"a", ""} {
		t.Run(fmt.Sprintf("dir=%q", dir), func(t *testing.T) {
			v := setup(t, fewFiles)
			v.write("a/1.txt", "1 edited")
			v.write("a/2.txt", "2 edited")
			v.write("a/sub/x.txt", "x")
			sent := false
			v.front(func(_ http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodGet && !sent {
					sent = true
					files := map[string]string{"1.txt": "other", "2.txt": "other", "sub/x.txt": "other"}
					if dir == "" {
						files = map[string]string{"a/1.txt": "other", "a/2.txt": "other", "a/sub/x.txt": "other"}
					}
					v.swapped(dir, files)
				}
				return false
			})
			w, _ := v.e.workspace(v.ws)
			err := v.e.push(context.Background(), w)
			if (err != nil) != (dir == "") || dir != "" && !v.e.Unsettled {
				t.Fatalf("push: %v, unsettled %v", err, v.e.Unsettled)
			}
			for _, p := range v.r.Paths(t, v.ws) {
				if v.remote(p) == "other" {
					t.Fatalf("%s of the other folder was sent", p)
				}
			}
		})
	}
}

// In a folder that was not replaced, what is in a file as it is sent goes, as always.
func TestFileChangesRightBeforeItIsSent(t *testing.T) {
	v := setup(t, fewFiles)
	v.write("a/1.txt", "edited")
	v.write("a/2.txt", "edited")
	sent := false
	v.front(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet && !sent { // a/1.txt goes first
			sent = true
			v.write("a/2.txt", "edited again")
		}
		return false
	})
	v.sync()
	v.server("one pass", with(fewFiles, "a/1.txt", "edited", "a/2.txt", "edited again"))
}

// A folder made meanwhile can get the number of the one it replaced: when it was made tells.
func TestFolderWithAReusedIDIsNotTheOneSeen(t *testing.T) {
	v := setup(t, fewFiles)
	w, _ := v.e.workspace(v.ws)
	items, _ := v.e.DB.Items(v.ws)
	fi, err := os.Stat(v.path("a"))
	if err != nil {
		t.Fatal(err)
	}
	n := entry{rel: "a", p: v.path("a"), fi: fi, inode: inode(v.path("a"), fi), birth: birth(v.path("a"), fi)}
	see := v.e.sight(w, v.e.DB.Get(folderKey(v.ws)), items, []entry{n})
	if err := see.still("a"); err != nil {
		t.Fatal(err)
	}
	n.birth++
	see = v.e.sight(w, v.e.DB.Get(folderKey(v.ws)), items, []entry{n})
	if err := see.still("a"); !errors.Is(err, errSwapped) {
		t.Fatalf("made at another time: %v", err)
	}
}

// The same for what is not read: a folder made, a move and a delete. What was to move is not
// deleted in its old place either.
func TestFolderReplacedBeforeARequest(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps a folder with an open file in its place")
	}
	other := map[string]string{"sub/x.txt": "other", "moved.txt": "other"}
	for name, change := range map[string]func(*env){
		"folder": func(v *env) { v.write("a/0.txt", "new"); mkdir(v.t, v.path("a/sub")) },
		"move":   func(v *env) { v.write("a/0.txt", "new"); rename(v.t, v.path("b.txt"), v.path("a/moved.txt")) },
		"delete": func(v *env) { os.Remove(v.path("a/1.txt")); os.Remove(v.path("a/2.txt")) },
	} {
		t.Run(name, func(t *testing.T) {
			v := setup(t, fewFiles)
			change(v)
			var after []string
			swapped := false
			v.front(func(_ http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodGet {
					return false
				}
				if swapped && !strings.Contains(r.URL.Path, "/upload-sessions") {
					after = append(after, r.Method+" "+r.URL.Path)
				}
				if !swapped {
					swapped = true
					v.swapped("a", other)
				}
				return false
			})
			w, _ := v.e.workspace(v.ws)
			if err := v.e.push(context.Background(), w); err != nil {
				t.Fatal(err)
			}
			if !swapped || len(after) != 0 || !v.e.Unsettled {
				t.Fatalf("replaced %v, then sent %v; unsettled %v", swapped, after, v.e.Unsettled)
			}
			if !slices.Contains(v.r.Paths(t, v.ws), "b.txt") {
				t.Fatal("b.txt was deleted")
			}
		})
	}
}

// A refusal brings back the server's version however often its download fails, and what is
// missing meanwhile is no delete.
func TestRefusalWhileDownloadsFail(t *testing.T) {
	v := setup(t, fewFiles)
	v.swapped("a", map[string]string{"1.txt": "older content", "2.txt": "2"})
	v.sync()
	if err := v.answer(false); err != nil {
		t.Fatal(err)
	}
	fail := true
	v.front(func(w http.ResponseWriter, r *http.Request) bool {
		if fail && strings.HasSuffix(r.URL.Path, "/download") {
			w.WriteHeader(http.StatusInternalServerError)
			return true
		}
		return false
	})
	now := v.e.Now
	v.e.Now = func() time.Time { // names the conflict copy, just before the file is put aside
		if v.read("a/1.txt") == "older content" {
			if w, _ := v.e.workspace(v.ws); w.Cursor != -1 {
				t.Errorf("put aside with the cursor at %d: a crash then loses the way back", w.Cursor)
			}
		}
		return now()
	}
	for range 3 {
		v.sync()
		if v.remote("a/1.txt") != "1" || held(v) != 0 {
			t.Fatalf("the server has %v, %d held", v.r.Paths(t, v.ws), held(v))
		}
	}
	fail = false
	for range 2 {
		v.sync()
	}
	if v.read("a/1.txt") != "1" {
		t.Fatal("not restored")
	}
}

// What a refusal could not bring back is still missing, so the user is asked again.
func TestRefusalThatRestoresNothingAsksAgain(t *testing.T) {
	v := setup(t, fewFiles)
	v.swapped("a", map[string]string{"2.txt": "2"})
	v.sync()
	if err := v.answer(false); err != nil {
		t.Fatal(err)
	}
	v.front(func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/download") {
			w.WriteHeader(http.StatusInternalServerError)
			return true
		}
		return false
	})
	for range 3 {
		v.sync()
		if v.server("refused", fewFiles); held(v) != 1 || v.question().Refused {
			t.Fatalf("%d held, asked %+v", held(v), v.question())
		}
	}
}

// A refusal is for the folder asked about: what is changed in another one put there since stays,
// and is asked about.
func TestRefusalIsForTheFoldersAsked(t *testing.T) {
	v := setup(t, fewFiles)
	v.swapped("a", map[string]string{"1.txt": "older content", "2.txt": "2"})
	v.sync()
	asked := v.question()
	if err := v.answer(false); err != nil {
		t.Fatal(err)
	}
	rename(t, v.path("a"), v.root+"-first")
	v.write("a/1.txt", "third")
	v.write("a/2.txt", "2")
	v.sync()
	v.server("another folder", fewFiles)
	if q := v.question(); v.read("a/1.txt") != "third" || held(v) != 1 || q.ID == asked.ID || q.Refused {
		t.Fatalf("a/1.txt is %q, %d held, %+v", v.read("a/1.txt"), held(v), q)
	}
}

// A folder that another takes the place of while a refusal is acted on: what is in that one is
// not put aside from then on.
func TestFolderReplacedDuringARefusal(t *testing.T) {
	v := setup(t, fewFiles)
	v.swapped("a", map[string]string{"1.txt": "older content", "2.txt": "older content"})
	v.sync()
	if err := v.answer(false); err != nil {
		t.Fatal(err)
	}
	if err := v.e.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	now, first := v.e.Now, true
	v.e.Now = func() time.Time { // just before the first of the two is put aside
		if first {
			first = false
			rename(t, v.path("a"), v.root+"-first")
			v.write("a/1.txt", "third")
			v.write("a/2.txt", "third")
		}
		return now()
	}
	w, _ := v.e.workspace(v.ws)
	if err := v.e.push(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	if v.exists("a/1.txt") == v.exists("a/2.txt") || !v.e.Unsettled {
		t.Fatalf("on disk %v, unsettled %v", tree(t, v.path("a")), v.e.Unsettled)
	}
}

// What the server changed in a replaced folder waits for the answer: applied before, the change
// would hide that the folder is another one, and all else in it would be sent.
func TestServerChangeInAReplacedFolderWaits(t *testing.T) {
	changes := map[string]struct {
		change func(v *env)
		want   []string // with this on the server
	}{
		"new version": {func(v *env) { v.r.Put(v.t, v.ws, "a/1.txt", []byte("newer")) }, []string{"a/1.txt", "newer"}},
		"trashed":     {func(v *env) { v.r.Remove(v.t, v.ws, "a/1.txt") }, []string{"a/1.txt", "-"}},
		"sub trashed": {func(v *env) { v.r.Remove(v.t, v.ws, "a/sub/4.txt") }, []string{"a/sub/4.txt", "-"}},
		"none":        {func(v *env) {}, nil},
		"sub renamed": {func(v *env) { v.r.Rename(v.t, v.ws, "a/sub", "under") }, []string{"a/sub/4.txt", "-", "a/under/4.txt", "4"}},
		"renamed":     {func(v *env) { v.r.Rename(v.t, v.ws, "a/1.txt", "one.txt") }, []string{"a/1.txt", "-", "a/one.txt", "1"}},
	}
	for name, c := range changes {
		for _, dir := range []string{"a", ""} {
			for _, local := range []string{"changed", "missing"} {
				for _, when := range []string{"before", "after", "snapshot", "refused"} { // the change, and the question or its answer
					t.Run(fmt.Sprintf("%s/dir=%q/%s/%s", name, dir, local, when), func(t *testing.T) {
						all := with(fewFiles, "a/sub/4.txt", "4")
						v := setup(t, all)
						files := with(all, "a/1.txt", "older content", "a/new.txt", "of another folder")
						if local == "missing" {
							delete(files, "a/1.txt")
						}
						if dir == "a" {
							files = map[string]string{"2.txt": "2", "sub/4.txt": "4", "new.txt": "of another folder"}
							if local == "changed" {
								files["1.txt"] = "older content"
							}
						}
						v.swapped(dir, files)
						if when == "after" {
							v.sync()
						}
						c.change(v)
						if when == "snapshot" {
							w, err := v.e.workspace(v.ws)
							if w.Cursor = -1; err != nil || v.e.DB.PutWorkspace(w) != nil {
								t.Fatal(err)
							}
						}
						want := with(all, c.want...)
						for range 3 {
							v.sync()
							v.server("before the answer", want)
						}
						if held(v) != 1 || v.exists("a/1.txt") != (local == "changed") || local == "changed" && v.read("a/1.txt") != "older content" {
							t.Fatalf("%d held, want 1; here %v", held(v), tree(t, v.path("")))
						}
						if n := v.told("Could not"); n != 0 {
							t.Fatalf("told of %d failures", n)
						}
						if err := v.answer(when != "refused"); err != nil {
							t.Fatal(err)
						}
						for range 3 {
							v.sync()
						}
						if v.remote("a/new.txt") != "of another folder" || held(v) != 0 || v.question() != (Asked{}) {
							t.Fatalf("confirmed: the server has %v, %d held, %+v", v.r.Paths(t, v.ws), held(v), v.question())
						}
						if here := v.exists("a/1.txt") || v.exists("a/one.txt"); name == "none" && here != (local == "changed" || when == "refused") {
							t.Fatalf("answered: here %v", tree(t, v.path("")))
						}
						if name == "new version" && (v.read("a/1.txt") != "newer" || v.remote("a/1.txt") != "newer") {
							t.Fatalf("a/1.txt is %q here, %q there", v.read("a/1.txt"), v.remote("a/1.txt"))
						}
						if name == "trashed" && v.exists("a/1.txt") {
							t.Fatalf("a/1.txt is back: %v", tree(t, v.path("")))
						}
					})
				}
			}
		}
	}
}

// A folder the server moves out of a replaced folder waits there too: moved here at once, what is
// missing in it would read as an ordinary delete.
func TestServerMovesAFolderOutOfAReplacedFolder(t *testing.T) {
	for _, snapshot := range []bool{false, true} {
		v := setup(t, with(fewFiles, "a/sub/4.txt", "4"))
		v.swapped("a", map[string]string{"1.txt": "1", "2.txt": "2"})
		if _, err := v.e.plain[v.ws].MoveFolder(context.Background(), v.r.ID(t, v.ws, "a/sub"), "", "sub"); err != nil {
			t.Fatal(err)
		}
		if snapshot {
			w, err := v.e.workspace(v.ws)
			if w.Cursor = -1; err != nil || v.e.DB.PutWorkspace(w) != nil {
				t.Fatal(err)
			}
		}
		for range 3 {
			v.sync()
			v.server("before the answer", with(fewFiles, "sub/4.txt", "4"))
		}
		if held(v) == 0 {
			t.Fatal("not asked")
		}
		if err := v.answer(false); err != nil {
			t.Fatal(err)
		}
		v.sync()
		v.sync()
		if v.server("refused", with(fewFiles, "sub/4.txt", "4")); v.read("sub/4.txt") != "4" || held(v) != 0 {
			t.Fatalf("refused: here %v, %d held", tree(t, v.path("")), held(v))
		}
	}
}

// A change made on the server after the answer comes with the next pass, and only into the
// folder the answer was about.
func TestServerChangeAfterTheAnswer(t *testing.T) {
	for _, confirm := range []bool{true, false} {
		for _, another := range []bool{false, true} {
			t.Run(fmt.Sprintf("confirm=%v/another=%v", confirm, another), func(t *testing.T) {
				v := setup(t, fewFiles)
				v.swapped("a", map[string]string{"1.txt": "older content", "2.txt": "2", "new.txt": "new"})
				v.sync()
				if err := v.answer(confirm); err != nil {
					t.Fatal(err)
				}
				if another {
					rename(t, v.path("a"), v.root+"-first")
					v.write("a/1.txt", "third")
					v.write("a/2.txt", "2")
					v.write("a/new.txt", "third")
				}
				v.r.Put(t, v.ws, "a/1.txt", []byte("newer"))
				if another {
					for range 3 {
						v.sync()
						v.server("another folder", with(fewFiles, "a/1.txt", "newer"))
					}
					if v.read("a/1.txt") != "third" || held(v) != 1 {
						t.Fatalf("a/1.txt is %q, %d held", v.read("a/1.txt"), held(v))
					}
					return
				}
				if err := v.e.Poll(context.Background()); err != nil {
					t.Fatal(err)
				}
				if v.read("a/1.txt") != "newer" {
					t.Fatalf("a/1.txt is %q", v.read("a/1.txt"))
				}
				for range 3 {
					v.sync()
				}
				if v.remote("a/1.txt") != "newer" || v.remote("a/new.txt") != "new" || held(v) != 0 {
					t.Fatalf("the server has %v, %d held", v.r.Paths(t, v.ws), held(v))
				}
			})
		}
	}
}

// The folder a refusal made is one like any other once another has been taken for the synced one.
func TestFolderMadeByARefusalComesBack(t *testing.T) {
	v := setup(t, fewFiles)
	if err := os.RemoveAll(v.path("")); err != nil {
		t.Fatal(err)
	}
	v.sync()
	if err := v.answer(false); err != nil {
		t.Fatal(err)
	}
	v.sync()
	v.all("restored")
	made := v.root + "-made"
	v.copyOf(v.root + "-copy")
	rename(t, v.path(""), made)
	rename(t, v.root+"-copy", v.path(""))
	v.sync()
	if held(v) != 0 {
		t.Fatal("a whole copy asks")
	}
	rename(t, v.path(""), v.root+"-copy")
	rename(t, made, v.path(""))
	v.write("b.txt", "older content")
	v.write("new.txt", "new")
	v.r.Put(t, v.ws, "b.txt", []byte("newer"))
	for range 3 {
		v.sync()
		v.server("before the answer", with(fewFiles, "b.txt", "newer"))
	}
}

// A reader sends nothing and is not asked: what the server changes comes at once.
func TestServerChangeInAReplacedFolderOfAReader(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, fewFiles)
	f.reader = true
	v.swapped("a", map[string]string{"1.txt": "1", "2.txt": "older content"})
	v.r.Put(t, v.ws, "a/1.txt", []byte("newer"))
	v.sync()
	if v.read("a/1.txt") != "newer" || held(v) != 0 {
		t.Fatalf("a/1.txt is %q, %d held", v.read("a/1.txt"), held(v))
	}
}

// Many files of a folder missing here are asked about, also when a new file of the server's has
// made the folder again.
func TestManyDeletedFilesInAFolderMadeAgainByAPull(t *testing.T) {
	files := map[string]string{"b.txt": "b"}
	for i := range 30 {
		files[fmt.Sprintf("a/%d.txt", i)] = "x"
	}
	v := setup(t, files)
	os.RemoveAll(v.path("a"))
	v.r.Put(t, v.ws, "a/new.txt", []byte("new"))
	for range 2 {
		v.sync()
		v.server("before the answer", with(files, "a/new.txt", "new"))
	}
	if held(v) != 30 {
		t.Fatalf("%d held, want 30", held(v))
	}
}

// An answer is for a changed file as it was when the user was asked: one that changes again
// before it is sent stays here, all else goes, and it is asked about anew.
func TestConfirmationIsForWhatAFileWasThen(t *testing.T) {
	old := func(v *env, rel string, ago time.Duration) {
		v.t.Helper()
		at := time.Now().Add(-ago)
		if err := os.Chtimes(v.path(rel), at, at); err != nil {
			v.t.Fatal(err)
		}
	}
	// a/1.txt, a/2.txt and b.txt are changed and d.txt missing in another workspace folder.
	asked := func(t *testing.T) *env {
		v := setup(t, fewFiles)
		v.swapped("", with(fewFiles, "a/1.txt", "older 1", "a/2.txt", "older 2", "b.txt", "older b", "d.txt", "-"))
		for _, p := range []string{"a/1.txt", "a/2.txt", "b.txt"} {
			old(v, p, time.Hour)
		}
		v.sync()
		if v.server("asked", fewFiles); held(v) != 4 {
			t.Fatalf("%d held, want 4", held(v))
		}
		return v
	}
	yes := func(v *env) {
		v.t.Helper()
		if err := v.answer(true); err != nil {
			v.t.Fatal(err)
		}
	}
	rest := with(fewFiles, "a/2.txt", "older 2", "b.txt", "older b", "d.txt", "-")
	done := func(v *env, want map[string]string) {
		v.t.Helper()
		if v.server("all confirmed", want); held(v) != 0 || v.question().ID != "" {
			v.t.Fatalf("%d held, asked %+v", held(v), v.question())
		}
	}
	for _, c := range []struct {
		name   string
		change func(v *env)
		want   string
	}{
		{"before the answer", func(v *env) { v.write("a/1.txt", "newer"); v.sync(); yes(v) }, "newer"},
		{"after the answer", func(v *env) { yes(v); v.write("a/1.txt", "newer") }, "newer"},
		{"same size", func(v *env) { yes(v); v.write("a/1.txt", "OLDER 1") }, "OLDER 1"},
		{"same time", func(v *env) {
			yes(v)
			fi, err := os.Lstat(v.path("a/1.txt"))
			if err != nil {
				t.Fatal(err)
			}
			v.write("a/1.txt", "newer")
			if err := os.Chtimes(v.path("a/1.txt"), fi.ModTime(), fi.ModTime()); err != nil {
				t.Fatal(err)
			}
		}, "newer"},
		{"same size and time", func(v *env) {
			yes(v)
			fi, err := os.Lstat(v.path("a/1.txt"))
			if err != nil {
				t.Fatal(err)
			}
			v.write("a/new", "OLDER 1")
			rename(t, v.path("a/new"), v.path("a/1.txt"))
			if err := os.Chtimes(v.path("a/1.txt"), fi.ModTime(), fi.ModTime()); err != nil {
				t.Fatal(err)
			}
		}, "OLDER 1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := asked(t)
			first := v.question().ID
			c.change(v)
			v.e.Unsettled = false
			v.sync()
			if v.server("confirmed", rest); !v.e.Unsettled {
				t.Fatal("no new pass comes soon to ask")
			}
			v.sync()
			if v.server("asked anew", rest); held(v) != 1 || v.question().Allowed || v.question().ID == first {
				t.Fatalf("%d held, asked %+v after %q", held(v), v.question(), first)
			}
			yes(v)
			v.sync()
			done(v, with(rest, "a/1.txt", c.want))
		})
	}
	t.Run("twice", func(t *testing.T) {
		v := asked(t)
		seen := map[string]bool{}
		for _, data := range []string{"newer", "newer still"} {
			seen[v.question().ID] = true
			yes(v)
			v.write("a/1.txt", data)
			v.sync()
			v.sync()
			if v.server("asked anew", rest); held(v) != 1 || seen[v.question().ID] {
				t.Fatalf("%d held, asked %+v after %v", held(v), v.question(), seen)
			}
		}
	})
	t.Run("only looked at", func(t *testing.T) {
		v := asked(t)
		if err := errors.Join(os.Chmod(v.path("a/1.txt"), 0o600), os.Chmod(v.path("a/1.txt"), 0o644)); err != nil {
			t.Fatal(err)
		}
		yes(v)
		v.sync()
		done(v, with(rest, "a/1.txt", "older 1"))
	})
	t.Run("gone since", func(t *testing.T) { // the answer was to use it, not to delete it
		v := asked(t)
		yes(v)
		os.Remove(v.path("a/1.txt"))
		v.sync()
		if v.remote("a/1.txt") != "1" || held(v) == 0 || v.question().Allowed {
			t.Fatalf("%d held, asked %+v, the server has %v", held(v), v.question(), v.r.Paths(t, v.ws))
		}
	})
	t.Run("missing then, back changed", func(t *testing.T) {
		v := asked(t)
		yes(v)
		v.write("d.txt", "another")
		v.sync()
		left := with(rest, "a/1.txt", "older 1", "d.txt", fewFiles["d.txt"])
		v.sync()
		if v.server("back", left); held(v) != 1 || v.question().Allowed {
			t.Fatalf("%d held, asked %+v", held(v), v.question())
		}
	})
	t.Run("while others are sent", func(t *testing.T) {
		v := asked(t)
		yes(v)
		sent := false
		v.front(func(_ http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodGet && !sent { // a/1.txt goes first
				sent = true
				v.write("a/2.txt", "newer")
			}
			return false
		})
		v.sync()
		left := with(rest, "a/1.txt", "older 1", "a/2.txt", fewFiles["a/2.txt"])
		if v.server("changed right before it was sent", left); !v.question().Allowed || !v.e.Unsettled {
			t.Fatalf("asked %+v, unsettled %v", v.question(), v.e.Unsettled)
		}
		v.sync()
		v.sync()
		if v.server("asked anew", left); held(v) != 1 || v.question().Allowed {
			t.Fatalf("%d held, asked %+v", held(v), v.question())
		}
	})
	t.Run("not sent at first", func(t *testing.T) { // the answer stays, for what it was
		for _, change := range []bool{false, true} {
			v := asked(t)
			yes(v)
			refuse := true
			v.front(func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodGet || !refuse {
					return false
				}
				refuse = false // a/1.txt goes first
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				return true
			})
			v.sync()
			if v.server("not sent", rest); !v.question().Allowed {
				t.Fatalf("asked %+v", v.question())
			}
			if !change {
				v.sync()
				done(v, with(rest, "a/1.txt", "older 1"))
				continue
			}
			v.write("a/1.txt", "newer")
			v.sync()
			v.sync()
			if v.server("changed after it", rest); held(v) != 1 || v.question().Allowed {
				t.Fatalf("%d held, asked %+v", held(v), v.question())
			}
		}
	})
	t.Run("changing all the time", func(t *testing.T) {
		v := asked(t)
		v.e.Settle = time.Minute
		first, warned := v.question(), v.told("missing or changed")
		save := func(i int) { // now being written, now a little older
			v.write("a/1.txt", fmt.Sprintf("save %d", i))
			old(v, "a/1.txt", time.Duration(i%2*2)*time.Minute)
			v.sync()
		}
		for i := range 6 {
			save(i)
			if q := v.question(); q != first || held(v) != 4 {
				t.Fatalf("save %d: %d held, asked %+v after %+v", i, held(v), q, first)
			}
		}
		yes(v)
		v.write("a/new.txt", "new")
		old(v, "a/new.txt", time.Hour)
		left := with(rest, "a/new.txt", "new")
		for i := range 6 {
			save(i)
			v.server("the rest is sent", left)
			if held(v) != 0 || v.told("missing or changed") != warned || v.told("a/1.txt in") != 1 {
				t.Fatalf("save %d: %d held, asked %+v, told %d times it changed and %d times to wait", i, held(v), v.question(), v.told("missing or changed"), v.told("a/1.txt in"))
			}
		}
		old(v, "a/1.txt", time.Hour)
		v.sync()
		v.sync()
		if v.server("left alone", left); held(v) != 1 || v.question().Allowed {
			t.Fatalf("%d held, asked %+v", held(v), v.question())
		}
		yes(v)
		v.sync()
		done(v, with(left, "a/1.txt", "save 5"))
	})
}
