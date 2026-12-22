//go:build !windows

package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// Replaced only by tests, for file systems that lack them.
var renameExcl, hardLink = renameNoReplace, os.Link

// renameNew moves src to dst only while nothing is at dst, so a file that appears there
// meanwhile is never replaced: with a rename that refuses an existing destination
// (renameNoReplace, rename_linux.go and rename_darwin.go). Where the file system has none (NFS),
// a regular file gets a hard link and then loses src; when src cannot be removed the link goes
// again, so a failed move leaves no second copy. Anything else is not linked (macOS would link a
// symlink's target). With neither (exFAT and FAT on macOS), src stays where it is and the error
// says so: there is no fallback to a check and a plain rename, which could replace a file.
func renameNew(src, dst string) error {
	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	err = renameExcl(src, dst)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrExist):
		return fs.ErrExist
	case !unsupported(err):
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
	}
	if fi.Mode().IsRegular() {
		lerr := hardLink(src, dst)
		if lerr == nil {
			err := os.Remove(src)
			if err == nil {
				return nil
			}
			// Only the link just made: something else saved at dst since stays.
			if now, lerr := os.Lstat(dst); lerr == nil && os.SameFile(fi, now) {
				err = errors.Join(err, os.Remove(dst))
			}
			return err
		}
		if errors.Is(lerr, fs.ErrExist) {
			return fs.ErrExist
		}
		err = lerr
	}
	return fmt.Errorf("%s stays where it is: this disk cannot move it to %s without the risk of replacing a file saved there meanwhile, so move it yourself: %w", src, dst, err)
}

// unsupported reports that the file system or kernel lacks the call or its flag.
func unsupported(err error) bool {
	return errors.Is(err, errors.ErrUnsupported) || errors.Is(err, syscall.EINVAL)
}
