package main

import (
	"errors"
	"os"
	"syscall"
)

// lockRoots locks the sync folders that exist, for as long as the returned files stay open. KyDrive
// and Krotri Drive use different folders, but a link can lead both to one. A folder made later is
// new, so no other app is in it. File systems without locks give no protection, not a failure.
func lockRoots(dirs ...string) (held []*os.File, err error) {
	for _, dir := range dirs {
		f, err := os.Open(dir)
		if err != nil {
			continue
		}
		if errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB), syscall.EWOULDBLOCK) {
			f.Close()
			for _, h := range held {
				h.Close()
			}
			return nil, errRootUsed
		}
		held = append(held, f)
	}
	return held, nil
}
