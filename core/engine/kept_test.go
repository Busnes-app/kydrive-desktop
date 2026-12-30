package engine

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// keptInSight fails unless exactly one file here holds content, in Unsynced/ under a name a person sees
// and this app does not ignore, listed once and told once, both with where it is.
func (v *env) keptInSight(content string) {
	v.t.Helper()
	var at []string
	filepath.WalkDir(v.root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if b, _ := os.ReadFile(p); string(b) == content {
				rel, _ := filepath.Rel(v.root, p)
				at = append(at, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	if len(at) != 1 || !strings.HasPrefix(at[0], Unsynced+"/") || strings.HasPrefix(path.Base(at[0]), ".") || ignored(path.Base(at[0])) {
		v.t.Fatalf("%q is at %q; %v", content, at, tree(v.t, v.root))
	}
	issues, err := v.e.DB.Issues()
	if err != nil {
		v.t.Fatal(err)
	}
	if issues = slices.DeleteFunc(issues, func(i Issue) bool { return i.Kind != "unsynced" || i.Path != at[0] }); len(issues) != 1 {
		v.t.Errorf("%s is listed %d times", at[0], len(issues))
	}
	all, err := v.e.DB.Activity(0)
	if err != nil {
		v.t.Fatal(err)
	}
	told := 0
	for _, a := range all {
		if a.Level == "warn" && strings.Contains(a.Message, at[0]) { // a shell raises a notice for each
			told++
		}
	}
	if told != 1 {
		v.t.Errorf("%s was told %d times: %+v", at[0], told, all)
	}
}

// takenCase has a removal find another file, "saved", than the one it read, while its old name is taken by
// a third, "again".
type takenCase struct {
	temp bool   // the file is a download a crash left
	at   string // the step at which both come: "last", the last name, or "aside"
	do   func(v *env)
}

func takenCases(t *testing.T) map[string]takenCase {
	wipe := func(v *env) { v.e.StartWipe() }
	unchoose := func(v *env) { v.e.Choose(t.Context(), nil) }
	version := func(v *env) { v.r.Put(t, v.ws, "Docs/a.txt", []byte("third")); v.sync() }
	return map[string]takenCase{
		"wipe": {false, "last", wipe}, "unchoose": {false, "last", unchoose}, "new version": {false, "last", version},
		"temp of a wipe": {true, "last", wipe}, "temp, unchoose": {true, "last", unchoose},
		"wipe, aside": {false, "aside", wipe}, "unchoose, aside": {false, "aside", unchoose}, "new version, aside": {false, "aside", version},
	}
}

// run runs the case; crash ends the process, so to say, right after both saves. disk, if not nil, changes
// what the disk can do once the files are there.
func (tc takenCase) run(v *env, crash bool, disk func()) {
	t := v.t
	t.Helper()
	var from, name string // the file to replace, and the name it had
	if tc.temp {
		from = v.leftDownload()
	}
	if disk != nil {
		disk()
	}
	ran := false
	both := func(over string) {
		ran = true
		saveOver(t, over)
		if err := os.WriteFile(name, []byte("again"), 0o600); err != nil {
			t.Error(err)
		}
		if crash {
			// Else one of the two gets that name back, as an ordinary edit.
			if missing(v.path("Docs/a.txt")) {
				v.write("Docs/a.txt", "there")
			}
			panic("crash")
		}
	}
	asides := func() []string { all, _ := filepath.Glob(v.path("Docs/" + asidePrefix + "*")); return all }
	if tc.at == "aside" {
		testAfterAside = func() { testAfterAside = nil; name = v.path("Docs/a.txt"); both(asides()[0]) }
	} else {
		testBeforeDiscard = func() {
			if all := asides(); from == "" && len(all) == 1 {
				from = all[0]
			}
			if from != "" && !missing(from) {
				testBeforeDiscard, name = nil, from
				was, _ := os.ReadFile(from)
				testStaged = func() {
					testStaged = nil
					for _, p := range asides() {
						if now, _ := os.ReadFile(p); p != name && string(now) == string(was) {
							both(p)
						}
					}
				}
			}
		}
	}
	func() {
		defer func() {
			testAfterAside, testBeforeDiscard, testStaged = nil, nil, nil
			if p := recover(); p != nil && p != "crash" {
				panic(p)
			}
		}()
		tc.do(v)
	}()
	if !ran {
		t.Fatal("not reached")
	}
}

// A file that a removal finds to be the user's while its old name is taken is kept where a person sees
// it, and the person is told; also when that was cut off and the next pass does it.
func TestAFileWhoseNameIsTakenIsKeptInSight(t *testing.T) {
	for how, tc := range takenCases(t) {
		for _, crash := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, crash %v", how, crash), func(t *testing.T) {
				v := setup(t, map[string]string{"Docs/a.txt": "first"})
				tc.run(v, crash, nil)
				for range 2 {
					if crash {
						v.e.Memory = NewMemory()
						v.e.Sync(t.Context())
						tc.do(v)
					}
					v.keptInSight("saved")
					if got := v.everywhere(); !slices.Contains(got, "again") && v.remote("Docs/a.txt") != "again" {
						t.Fatalf("the other save is gone: %q", got)
					}
				}
				if as := v.asides(); len(as) != 0 {
					t.Errorf("still aside: %v", as)
				}
			})
		}
	}
}

// A hidden temp file that is not the app's own gets a name a person sees, with the type of its content.
func TestAStrangeTempIsKeptInSight(t *testing.T) {
	v := setup(t, map[string]string{"Docs/a.txt": "first"})
	v.write("Docs/.kydrive-7.tmp", "mine")
	v.write("Docs/.kydrive-7-probe.tmp", "%PDF-1.4 mine")
	v.write("Docs/.kydrive-8.tmp", "too")
	v.write("Docs/.kydrive-8-probe.tmp", "as well")
	if err := v.e.StartWipe(); err != nil {
		t.Fatal(err)
	}
	want := []string{"Unsynced/Docs/Docs/recovered-7.pdf", "Unsynced/Docs/Docs/recovered-7.txt", "Unsynced/Docs/Docs/recovered-8 (2).txt", "Unsynced/Docs/Docs/recovered-8.txt"}
	if got := tree(t, v.root); !slices.Equal(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
	for _, content := range []string{"mine", "%PDF-1.4 mine", "too", "as well"} {
		v.keptInSight(content)
	}
}
