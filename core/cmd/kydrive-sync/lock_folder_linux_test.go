package main

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func lockCore(t *testing.T, root string) *daemon {
	t.Helper()
	d, err := newDaemon(t.TempDir(), root, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.close() })
	return d
}

// Whoever tidies the folder can take the lock file away or put another in its place, at any
// moment of a pass. The folder stays taken all the time, by whatever path it is reached.
func TestTheFolderStaysTakenWithoutItsLockFile(t *testing.T) {
	home := t.TempDir()
	root, second := filepath.Join(home, "A"), filepath.Join(home, "B")
	if err := errors.Join(os.Mkdir(root, 0o700), os.Symlink("A", second)); err != nil {
		t.Fatal(err)
	}
	d := lockCore(t, root)
	if err := d.holdRoot(root); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(root, rootLock)
	for name, tidy := range map[string]func() error{
		"removed": func() error { return os.Remove(lock) },
		"replaced": func() error {
			return errors.Join(os.WriteFile(lock+"2", nil, 0o600), os.Rename(lock+"2", lock))
		},
	} {
		if err := tidy(); err != nil {
			t.Fatal(err)
		}
		// Before the first app has noticed.
		if err := lockCore(t, second).holdRoot(second); !errors.Is(err, errRootUsed) {
			t.Errorf("%s: another app by another path: %v", name, err)
		}
		if err := d.holdRoot(root); err != nil {
			t.Errorf("%s: the app that has it: %v", name, err)
		}
		held(t, root, name+", and locked again")
	}
	d.close()
	if err := lockCore(t, second).holdRoot(second); err != nil {
		t.Errorf("after the first app ended: %v", err)
	}
}

// Another process, in a session of its own, finds the folder taken too.
func TestTheFolderIsTakenForEverySession(t *testing.T) {
	if root := os.Getenv("KYDRIVE_TEST_FOLDER"); root != "" {
		err := lockCore(t, root).holdRoot(root)
		os.Stdout.WriteString(map[bool]string{true: "taken\n", false: "free\n"}[errors.Is(err, errRootUsed)])
		return
	}
	home := t.TempDir()
	root, second := filepath.Join(home, "A"), filepath.Join(home, "B")
	if err := errors.Join(os.Mkdir(root, 0o700), os.Symlink("A", second)); err != nil {
		t.Fatal(err)
	}
	ask := func() string {
		c := exec.Command(os.Args[0], "-test.run=^TestTheFolderIsTakenForEverySession$")
		c.Env = append(os.Environ(), "KYDRIVE_TEST_FOLDER="+second)
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		out, err := c.Output()
		if err != nil {
			t.Fatal(err)
		}
		first, _, _ := strings.Cut(string(out), "\n")
		return first
	}
	d := lockCore(t, root)
	if err := errors.Join(d.holdRoot(root), os.Remove(filepath.Join(root, rootLock))); err != nil {
		t.Fatal(err)
	}
	if got := ask(); got != "taken" {
		t.Errorf("with the lock file removed: %s", got)
	}
	d.close()
	if got := ask(); got != "free" {
		t.Errorf("after the app ended: %s", got)
	}
}

// A folder put in the place of the locked one is locked as well, and the old one stays taken
// until no operation can be at work in it.
func TestAReplacedFolderIsLockedAndTheOldOneKept(t *testing.T) {
	home := t.TempDir()
	root, moved := filepath.Join(home, "A"), filepath.Join(home, "moved")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	d := lockCore(t, root)
	if err := errors.Join(d.holdRoot(root), os.Rename(root, moved)); err != nil {
		t.Fatal(err)
	}
	if err := d.holdRoot(root); err != nil {
		t.Errorf("nothing there: %v", err)
	}
	if err := lockCore(t, moved).holdRoot(moved); !errors.Is(err, errRootUsed) {
		t.Errorf("the moved folder: %v", err)
	}
	if err := errors.Join(os.Mkdir(root, 0o700), d.holdRoot(root)); err != nil {
		t.Fatal(err)
	}
	held(t, root, "the new folder")
	if err := lockCore(t, moved).holdRoot(moved); !errors.Is(err, errRootUsed) {
		t.Errorf("the moved folder, a new one in its place: %v", err)
	}
	d.letGo()
	if err := lockCore(t, moved).holdRoot(moved); err != nil {
		t.Errorf("the moved folder, once nothing works in it: %v", err)
	}
	held(t, root, "the new folder still")

	// The other app was first in the new one.
	if err := errors.Join(os.Rename(root, moved+"2"), os.Mkdir(root, 0o700), lockCore(t, root).holdRoot(root)); err != nil {
		t.Fatal(err)
	}
	if err := d.holdRoot(root); !errors.Is(err, errRootUsed) {
		t.Errorf("another app's folder: %v", err)
	}
}

// A folder that was moved away, or whose disk was pulled, is free with the next pass: another app
// can use it, and its disk can be ejected.
func TestAPassGivesUpAFolderThatIsNotThere(t *testing.T) {
	for name, again := range map[string]bool{"nothing in its place": false, "a new one in its place": true} {
		home := t.TempDir()
		root, moved := filepath.Join(home, "A"), filepath.Join(home, "moved")
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		d := lockCore(t, root)
		if err := errors.Join(d.holdRoot(root), os.Rename(root, moved)); err != nil {
			t.Fatal(err)
		}
		if again {
			if err := errors.Join(os.Mkdir(root, 0o700), d.holdRoot(root)); err != nil {
				t.Fatal(err)
			}
		}
		d.pass(t.Context(), false)
		if err := lockCore(t, moved).holdRoot(moved); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Another user of the computer can take any name. That stops nobody's sync, and the file in the
// folder still keeps a second app out. An owner that cannot be told counts as this user.
func TestANameTakenByAnotherUserStopsNothing(t *testing.T) {
	root := t.TempDir()
	fi, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", rootName(fi))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := lockCore(t, root).holdRoot(root); !errors.Is(err, errRootUsed) {
		t.Errorf("this user's: %v", err)
	}
	owner := nameOwner
	defer func() { nameOwner = owner }()
	nameOwner = func(string) (int, error) { return 0, errors.New("unknown") }
	if err := lockCore(t, root).holdRoot(root); !errors.Is(err, errRootUsed) {
		t.Errorf("an unknown one's: %v", err)
	}
	nameOwner = func(string) (int, error) { return os.Getuid() + 1, nil }
	if err := lockCore(t, root).holdRoot(root); err != nil {
		t.Errorf("another user's: %v", err)
	}
	if err := lockCore(t, root).holdRoot(root); !errors.Is(err, errRootUsed) {
		t.Error("two apps in one folder")
	}
}
