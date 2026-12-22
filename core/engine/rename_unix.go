//go:build !windows

package engine

import (
	"errors"
	"io/fs"
	"os"
)

// renameNew moves src to dst only while nothing is at dst: a hard link, then the removal of
// src, so a file that appears at dst meanwhile is never replaced. When src cannot be removed
// the link goes again, so a failed move leaves no second copy. Where links do not work (some
// file systems), and for anything but a regular file (macOS would link a symlink's target), it
// falls back to a rename after a check.
func renameNew(src, dst string) error {
	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if fi.Mode().IsRegular() {
		if err := os.Link(src, dst); err == nil {
			err := os.Remove(src)
			if err == nil {
				return nil
			}
			// Only the link just made: something else saved at dst since stays.
			if now, lerr := os.Lstat(dst); lerr == nil && os.SameFile(fi, now) {
				err = errors.Join(err, os.Remove(dst))
			}
			return err
		} else if errors.Is(err, fs.ErrExist) {
			return fs.ErrExist
		}
	}
	if !missing(dst) {
		return fs.ErrExist
	}
	return os.Rename(src, dst)
}
