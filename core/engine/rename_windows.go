package engine

import (
	"errors"
	"io/fs"
	"os"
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
