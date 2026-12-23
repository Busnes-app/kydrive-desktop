package engine

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// renameNew moves src to dst only while nothing is at dst. MoveFile, unlike os.Rename, never
// replaces, and fails whole. A link and a removal would not: a file open elsewhere can be
// linked but then neither of its names removed.
func renameNew(src, dst string) error {
	from, err := syscall.UTF16PtrFromString(src)
	if err != nil {
		return err
	}
	to, err := syscall.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}
	if err := syscall.MoveFile(from, to); errors.Is(err, fs.ErrExist) {
		return fs.ErrExist
	} else if err != nil {
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
	}
	return nil
}

// renameNewTo is renameNew from the open folder dir to the open folder to. Windows has no such move
// for open folders here, so it goes by path, once the file open in dir and the folder to are seen
// to be the ones at those paths: while they are open, no folder above them can be moved or replaced.
func renameNewTo(dir *os.Root, name string, to *os.Root, dst string) error {
	fi, err := dir.Lstat(name)
	if err != nil {
		return err
	}
	if !isLink(fi) { // a link is moved itself, and cannot be held open
		f, err := dir.Open(name)
		if err != nil {
			return err
		}
		defer f.Close()
		if fi, err = f.Stat(); err != nil {
			return err
		}
	}
	src := filepath.Join(dir.Name(), name)
	if at, err := os.Lstat(src); err != nil || !os.SameFile(fi, at) {
		return errAway
	}
	if a, err := to.Stat("."); err != nil {
		return err
	} else if b, err := os.Stat(to.Name()); err != nil || !os.SameFile(a, b) {
		return errAway
	}
	return renameNew(src, filepath.Join(to.Name(), dst))
}

// removeFolder removes the empty folder name in the open folder dir.
func removeFolder(dir *os.Root, name string) error {
	if fi, err := dir.Lstat(name); err != nil {
		return err
	} else if !fi.IsDir() {
		return errNoFolder
	}
	return dir.Remove(name)
}
