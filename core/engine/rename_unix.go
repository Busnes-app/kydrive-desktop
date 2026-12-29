//go:build !windows

package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// Replaced only by tests, for file systems that lack it. A path is relative to the open folder
// before it, or, for unix.AT_FDCWD, a whole one.
var renameExcl = renameNoReplace

// renameNew moves src to dst only while nothing is at dst, in one step: a rename that refuses
// an existing destination (renameNoReplace, rename_linux.go and rename_darwin.go), so a file
// saved meanwhile under either name is never replaced or removed. Where the file system has none
// (NFS, and exFAT and FAT on macOS), src stays where it is and the error says so. There is no
// fallback: a check and a plain rename could replace a file saved at dst, and a hard link and a
// removal could remove one saved at src.
func renameNew(src, dst string) error {
	return moved(src, dst, renameExcl(unix.AT_FDCWD, src, unix.AT_FDCWD, dst))
}

// renameNewTo is renameNew from the open folder dir to the open folder to, wherever those are by now.
func renameNewTo(dir *os.Root, name string, to *os.Root, dst string) error {
	d, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	t, err := to.Open(".")
	if err != nil {
		return err
	}
	defer t.Close()
	return moved(filepath.Join(dir.Name(), name), filepath.Join(to.Name(), dst), renameExcl(int(d.Fd()), name, int(t.Fd()), dst))
}

// renameRandom moves name from the open folder dir to dst in the open folder to on a disk without
// renameNewTo. dst has to be a random name, which nobody else gives a file between the look and the move.
func renameRandom(dir *os.Root, name string, to *os.Root, dst string) error {
	if _, err := to.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(fs.ErrExist, err)
	}
	d, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	t, err := to.Open(".")
	if err != nil {
		return err
	}
	defer t.Close()
	return unix.Renameat(int(d.Fd()), name, int(t.Fd()), dst)
}

// removeFolder removes the empty folder name in the open folder dir if it is the one of was, and
// never a file. Another empty folder that takes the name right after the check goes for it: there
// is no call that removes an open folder.
func removeFolder(dir *os.Root, name string, was fs.FileInfo) error {
	if now, err := dir.Lstat(name); err != nil {
		return err
	} else if !now.IsDir() {
		return errNoFolder
	} else if !os.SameFile(now, was) {
		return errSwapped
	}
	d, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	if err := unix.Unlinkat(int(d.Fd()), name, unix.AT_REMOVEDIR); err != nil {
		return &fs.PathError{Op: "remove", Path: filepath.Join(dir.Name(), name), Err: err}
	}
	return nil
}

func moved(src, dst string, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrExist):
		return fs.ErrExist
	case unsupported(err):
		return fmt.Errorf("%s stays where it is: this disk cannot move it to %s without the risk of replacing a file saved there meanwhile, so move it yourself: %w (%w)", src, dst, errNoSafeMove, err)
	default:
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
	}
}

// unsupported reports that the file system or kernel lacks the call or its flag.
func unsupported(err error) bool {
	return errors.Is(err, errors.ErrUnsupported) || errors.Is(err, syscall.EINVAL)
}
