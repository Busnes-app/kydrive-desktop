//go:build !windows

package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// The same on a disk without a safe move, with and without hard links.
func TestAFileWhoseNameIsTakenIsKeptInSightWithoutASafeMove(t *testing.T) {
	for how, tc := range takenCases(t) {
		for _, links := range []bool{true, false} {
			for _, crash := range []bool{false, true} {
				if strings.HasPrefix(how, "new") && !links {
					continue // a plain rename there
				}
				t.Run(fmt.Sprintf("%s, links %v, crash %v", how, links, crash), func(t *testing.T) {
					v := setup(t, map[string]string{"Docs/a.txt": "first"})
					tc.run(v, crash, func() {
						moving(t, false, nil, nil)
						if !links {
							unlinkable(t)
						}
					})
					if crash {
						v.e.Memory = NewMemory()
						v.e.Sync(t.Context())
						tc.do(v)
					}
					v.keptInSight("saved")
					if got := v.everywhere(); !slices.Contains(got, "again") && v.remote("Docs/a.txt") != "again" {
						t.Fatalf("the other save is gone: %q", got)
					}
				})
			}
		}
	}
}

// A hidden temp file that is not the app's own does not stay hidden on such a disk either.
func TestAStrangeTempIsKeptInSightWithoutASafeMove(t *testing.T) {
	v := setup(t, map[string]string{"Docs/a.txt": "first"})
	v.write("Docs/.kydrive-7.tmp", "mine")
	moving(t, false, nil, nil)
	if err := v.e.StartWipe(); err != nil {
		t.Fatal(err)
	}
	v.keptInSight("mine")
}

// What a program writes into a copy that is already deleted is kept in Unsynced/, and told.
func TestAWriteAfterARemovalIsTold(t *testing.T) {
	for _, temp := range []bool{false, true} {
		v := setup(t, map[string]string{"Docs/a.txt": "first"})
		at := v.path("Docs/a.txt")
		if temp {
			at = v.leftDownload()
		}
		f, err := os.OpenFile(at, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		testAfterDiscard = func() {
			if fi, err := f.Stat(); err == nil && fi.Sys().(*syscall.Stat_t).Nlink == 0 {
				testAfterDiscard = nil
				f.WriteAt([]byte("written late"), 0)
			}
		}
		v.e.StartWipe()
		if testAfterDiscard != nil {
			testAfterDiscard = nil
			t.Fatal("not deleted")
		}
		v.keptInSight("written late")
	}
}

// A file saved over the one that is being deleted, on a disk that can give it no name back: the removal
// moves it to Unsynced/ and is done.
func TestASaveWithoutAWayBackIsKeptInSight(t *testing.T) {
	v := setup(t, map[string]string{"Docs/a.txt": "first"})
	moving(t, false, nil, nil)
	unlinkable(t)
	testStaged = func() { testStaged = nil; saveOver(t, v.path("Docs/"+lastAside(v))) }
	defer func() { testStaged = nil }()
	if err := v.e.StartWipe(); err != nil {
		t.Fatal(err)
	}
	v.keptInSight("saved")
	if as := v.asides(); len(as) != 0 {
		t.Errorf("still aside: %v", as)
	}
}

// lastAside is the name of the only aside in Docs/.
func lastAside(v *env) string {
	v.t.Helper()
	all, _ := filepath.Glob(v.path("Docs/" + asidePrefix + "*"))
	if len(all) != 1 {
		v.t.Fatalf("asides: %q", all)
	}
	return filepath.Base(all[0])
}
