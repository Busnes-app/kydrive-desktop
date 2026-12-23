//go:build !windows

package engine

import (
	"os"
	"syscall"
)

// claimRename is renameNew where the system has no such call: it makes an empty file or folder
// at dst, which fails if anything is there, and renames src over it. A folder something was put
// in meanwhile is not replaced.
func claimRename(src, dst string) error {
	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if fi.IsDir() {
		err = os.Mkdir(dst, 0o700)
	} else {
		var f *os.File
		if f, err = os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err == nil {
			err = f.Close()
		}
	}
	if err != nil {
		return err
	}
	// Not os.Rename, which refuses even an empty folder at dst.
	if err = syscall.Rename(src, dst); err != nil {
		if fi, lerr := os.Lstat(dst); lerr == nil && (fi.IsDir() || fi.Size() == 0) {
			os.Remove(dst)
		}
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
	}
	return nil
}
