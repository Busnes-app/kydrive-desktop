//go:build unix

package engine

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// A folder that cannot be read says nothing about its files, whether the scan meets it so or
// it becomes so while the scan runs. Nothing is deleted, here or elsewhere in the workspace,
// until it can be read again.
func TestUnreadableFolderDeletesNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	for _, during := range []bool{false, true} {
		name := "before the scan"
		if during {
			name = "during the scan"
		}
		t.Run(name, func(t *testing.T) {
			v := setup(t, fewFiles)
			disk := v.root + "-disk"
			t.Cleanup(func() { os.Chmod(v.path("a"), 0o755) })
			if during {
				inScan(t, "/a", func() { rename(t, v.path("a"), disk) }) // its files are not listed
				inner := testInScan
				testInScan = func(p string) {
					inner(p)
					if p == v.path("d.txt") {
						mkdir(t, v.path("a"))
						os.Chmod(v.path("a"), 0)
					}
				}
			} else {
				os.Chmod(v.path("a"), 0)
			}
			if err := v.e.Sync(context.Background()); err == nil {
				t.Fatal("the pass reports nothing")
			}
			v.all("unreadable")
			if held(v) != 0 {
				t.Fatalf("%d held", held(v))
			}
			testInScan = nil
			os.Chmod(v.path("a"), 0o755)
			if during {
				os.Remove(v.path("a"))
				rename(t, disk, v.path("a"))
			}
			v.sync()
			v.all("readable again")
		})
	}
}

// With a link in the place of a file or folder, not every item was seen here: which folder holds
// them stays unknown, and so every delete is asked about.
func TestFolderWithALinkIsNotRecorded(t *testing.T) {
	aliases = true
	t.Cleanup(func() { aliases = runtime.GOOS == "darwin" })
	for _, rel := range []string{"a", "b.txt", "empty"} {
		t.Run(rel, func(t *testing.T) {
			v := setup(t, fewFiles)
			mkdir(t, v.path("empty"))
			v.sync()
			if err := v.e.DB.Set(folderKey(v.ws), ""); err != nil {
				t.Fatal(err)
			}
			rename(t, v.path(rel), v.root+"-elsewhere")
			if rel == "empty" { // a Finder alias
				v.write(rel, "book\x00\x00\x00\x00mark")
			} else if err := os.Symlink(v.root+"-elsewhere", v.path(rel)); err != nil {
				t.Fatal(err)
			}
			v.sync()
			if id := v.e.DB.Get(folderKey(v.ws)); id != "" {
				t.Fatalf("recorded %s", id)
			}
			os.Remove(v.path("d.txt"))
			v.sync()
			if v.all("linked"); held(v) != 1 {
				t.Fatalf("%d held, want 1", held(v))
			}
		})
	}
}

// On a disk with no safe move (exFAT on macOS, NFS) the folder made for confirmed deletes cannot
// be told from another that takes its place: the user is asked once more, about that folder.
func TestFolderMadeOnADiskWithoutASafeMove(t *testing.T) {
	moving(t, false, nil, nil)
	v := setup(t, fewFiles)
	os.RemoveAll(v.path(""))
	for _, left := range []map[string]string{fewFiles, {}} {
		v.sync()
		if v.server("asked", fewFiles); held(v) != 7 || v.question().Allowed {
			t.Fatalf("%d held, asked %+v", held(v), v.question())
		}
		if err := v.answer(true); err != nil {
			t.Fatal(err)
		}
		v.sync()
		v.server("confirmed", left)
	}
	left, err := filepath.Glob(filepath.Join(v.root, madePrefix+"*"))
	if err != nil || held(v) != 0 || len(left) != 0 || !v.exists("") {
		t.Fatalf("%d held, %v left, %v", held(v), left, err)
	}
}
