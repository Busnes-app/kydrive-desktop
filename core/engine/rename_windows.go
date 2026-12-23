package engine

import (
	"os"
	"syscall"
)

// renameNew renames src to dst in one step that fails with fs.ErrExist if anything is there:
// MoveFile, unlike os.Rename, never replaces.
func renameNew(src, dst string) error {
	from, err := syscall.UTF16PtrFromString(src)
	if err != nil {
		return err
	}
	to, err := syscall.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}
	if err := syscall.MoveFile(from, to); err != nil {
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
	}
	return nil
}
