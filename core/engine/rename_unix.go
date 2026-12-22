//go:build !windows

package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// Replaced only by tests, for file systems that lack it.
var renameExcl = renameNoReplace

// renameNew moves src to dst only while nothing is at dst, in one step: a rename that refuses
// an existing destination (renameNoReplace, rename_linux.go and rename_darwin.go), so a file
// saved meanwhile under either name is never replaced or removed. Where the file system has none
// (NFS, and exFAT and FAT on macOS), src stays where it is and the error says so. There is no
// fallback: a check and a plain rename could replace a file saved at dst, and a hard link and a
// removal could remove one saved at src.
func renameNew(src, dst string) error {
	switch err := renameExcl(src, dst); {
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
