package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// rootLock is in the sync folder itself, where every path to the folder finds the same file.
// Locking the folder would not do: NFS locks only what is open for writing.
const rootLock = ".kydrive-lock"

var flock = syscall.Flock // tests replace it

// holdRoot keeps other apps out of a sync folder for as long as this core runs. KyDrive and
// Krotri Drive use different folders, but a link can lead both to one. Without a certain lock
// nothing here is read or changed: the engine asks before every operation (engine.Hold). A
// folder that does not exist has nothing to protect; a pass makes it before it asks.
func (d *daemon) holdRoot(dir string) error {
	d.rootMu.Lock()
	defer d.rootMu.Unlock()
	if d.ended {
		return errEnded
	}
	p := filepath.Join(dir, rootLock)
	if held := d.rootLocks[dir]; held != nil {
		ours, err := held.Stat()
		now, nowErr := os.Lstat(p)
		if err == nil && nowErr == nil && os.SameFile(ours, now) {
			return nil
		}
		held.Close()
		delete(d.rootLocks, dir)
	}
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil {
		if err = flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			f.Close()
		}
	}
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return errRootUsed
	}
	if err != nil {
		var no syscall.Errno // without the path: the status shows this
		errors.As(err, &no)
		return fmt.Errorf("%w (%v)", errRootLock, no)
	}
	if d.rootLocks == nil {
		d.rootLocks = map[string]*os.File{}
	}
	d.rootLocks[dir] = f
	return nil
}
