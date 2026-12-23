package engine

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// renameNew renames src to dst in one step that fails with fs.ErrExist if anything is there.
func renameNew(src, dst string) error {
	err := unix.Renameat2(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.RENAME_NOREPLACE)
	if err == nil {
		return nil
	}
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP) {
		return claimRename(src, dst) // this file system or kernel has no such rename
	}
	return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
}
