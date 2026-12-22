//go:build unix

package engine

import (
	"context"
	"os"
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
