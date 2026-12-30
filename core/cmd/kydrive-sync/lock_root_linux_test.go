package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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
		t.Cleanup(func() { d.close() })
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

// A lock that cannot be had is no permission to sync: not at the start, nor in a later pass.
func TestNoSyncWithoutTheFolderLock(t *testing.T) {
	core := func(root string) *daemon {
		state := t.TempDir()
		d, err := newDaemon(state, root, filepath.Join(state, "s"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { d.close() })
		return d
	}
	for _, no := range []syscall.Errno{syscall.ENOLCK, syscall.EOPNOTSUPP, syscall.EBADF} {
		flock = func(int, int) error { return no }
		_, err := core(t.TempDir()).listen()
		flock = syscall.Flock
		if !errors.Is(err, errRootLock) {
			t.Errorf("%v: %v", no, err)
		}
	}
	// A link in the lock's place leads out of the folder.
	linked, outside := t.TempDir(), filepath.Join(t.TempDir(), "x")
	if err := os.Symlink(outside, filepath.Join(linked, rootLock)); err != nil {
		t.Fatal(err)
	}
	if _, err := core(linked).listen(); !errors.Is(err, errRootLock) || strings.Contains(err.Error(), linked) {
		t.Errorf("link: %v", err)
	}
	if _, err := os.Lstat(outside); err == nil {
		t.Error("the link was followed")
	}

	// The folder is made after the start, and another app has it by then.
	root := filepath.Join(t.TempDir(), "late")
	d := core(root)
	ln, err := d.listen()
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	other, err := os.Create(filepath.Join(root, rootLock))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	d.token, d.state = "t", "idle"
	d.pass(t.Context(), true)
	if d.state != "error" || d.lastErr != errRootUsed.Error() {
		t.Errorf("a pass in another app's folder: %s %q", d.state, d.lastErr)
	}
	other.Close()
	if err := d.holdRoot(root); err != nil {
		t.Errorf("after the other app ended: %v", err)
	}
	// Someone removes the lock file: the core takes the new one instead of trusting the old.
	if err := os.Remove(filepath.Join(root, rootLock)); err != nil {
		t.Fatal(err)
	}
	if err := d.holdRoot(root); err != nil {
		t.Fatal(err)
	}
	if err := core(root).holdRoot(root); !errors.Is(err, errRootUsed) {
		t.Errorf("after the lock file was removed: %v", err)
	}
	// Another app put its own file there and holds it.
	other, err = os.Create(filepath.Join(root, "new"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(other.Name(), filepath.Join(root, rootLock)); err != nil {
		t.Fatal(err)
	}
	if err := d.holdRoot(root); !errors.Is(err, errRootUsed) {
		t.Errorf("after the lock file was replaced: %v", err)
	}
}
