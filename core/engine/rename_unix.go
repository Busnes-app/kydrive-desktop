//go:build !windows

package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// Replaced only by tests, for file systems that lack it. A path is relative to the open folder
// before it, or, for unix.AT_FDCWD, a whole one.
var renameExcl = renameNoReplace

// renameNew moves src to dst only while nothing is at dst, in one step: a rename that refuses
// an existing destination (renameNoReplace, rename_linux.go and rename_darwin.go), so a file
// saved meanwhile under either name is never replaced or removed. Where the file system has none
// (NFS, and exFAT and FAT on macOS), src stays where it is and the error says so. There is no
// fallback: a check and a plain rename could replace a file saved at dst, and a hard link and a
// removal could remove one saved at src.
func renameNew(src, dst string) error {
	return moved(src, dst, renameExcl(unix.AT_FDCWD, src, unix.AT_FDCWD, dst))
}

// renameNewFrom is renameNew for the file name in the open folder dir, wherever that is by now.
func renameNewFrom(dir *os.Root, name, dst string) error {
	d, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	return moved(filepath.Join(dir.Name(), name), dst, renameExcl(int(d.Fd()), name, unix.AT_FDCWD, dst))
}

// renameNewIn is renameNew within the open folder dir.
func renameNewIn(dir *os.Root, src, dst string) error {
	d, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	return moved(filepath.Join(dir.Name(), src), filepath.Join(dir.Name(), dst), renameExcl(int(d.Fd()), src, int(d.Fd()), dst))
}

func moved(src, dst string, err error) error {
	switch {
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
