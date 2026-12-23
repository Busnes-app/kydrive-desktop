package engine

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// renameNew renames src to dst in one step that fails with fs.ErrExist if anything is there.
func renameNew(src, dst string) error {
	err := unix.RenamexNp(src, dst, unix.RENAME_EXCL)
	if err == nil {
		return nil
	}
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOTSUP) {
		return claimRename(src, dst) // this file system has no such rename
	}
	return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
}
