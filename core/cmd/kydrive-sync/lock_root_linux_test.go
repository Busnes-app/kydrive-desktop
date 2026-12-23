package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A link from one app's folder to the other's must not let both sync it.
func TestTwoAppsNeverSyncOneFolder(t *testing.T) {
	home := t.TempDir()
	core := func(state, folder string) *daemon {
		d, err := newDaemon(filepath.Join(home, state), filepath.Join(home, folder), filepath.Join(home, state, "s"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { d.db.Close() })
		return d
	}
	if err := os.Mkdir(filepath.Join(home, "A"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{"B", "C Accounts"} {
		if err := os.Symlink("A", filepath.Join(home, link)); err != nil {
			t.Fatal(err)
		}
	}
	a := core("a", "A")
	ln, err := a.listen()
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	for _, folder := range []string{"B", "C"} {
		if _, err := core(folder+"-state", folder).listen(); !errors.Is(err, errRootUsed) {
			t.Errorf("%s: %v", folder, err)
		}
	}
	other, err := core("d", "D").listen()
	if err != nil {
		t.Fatalf("an app with its own folder: %v", err)
	}
	other.Close()
	for _, f := range a.rootLocks {
		f.Close()
	}
	again, err := core("e", "B").listen()
	if err != nil {
		t.Fatalf("after the first app ended: %v", err)
	}
	again.Close()
}
