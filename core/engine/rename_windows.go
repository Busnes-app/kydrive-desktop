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

// renameNewFrom is renameNew for the file name in the open folder dir. Windows has no such move
// for an open folder here, so it goes by path, once the file open in dir is seen to be the one at
// that path: while it is open, no folder above it can be moved or replaced.
func renameNewFrom(dir *os.Root, name, dst string) error {
	f, err := dir.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	src := filepath.Join(dir.Name(), name)
	if at, err := os.Lstat(src); err != nil || !os.SameFile(fi, at) {
		return errAway
	}
	return renameNew(src, dst)
}

// renameNewIn is renameNew within the open folder dir.
func renameNewIn(dir *os.Root, src, dst string) error {
	return renameNewFrom(dir, src, filepath.Join(dir.Name(), dst))
}
