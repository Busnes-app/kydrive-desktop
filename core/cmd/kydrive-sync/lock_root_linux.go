package main

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// rootLock is in the sync folder itself, where every path to the folder, and every computer that
// has it mounted, finds the same file. Locking the folder would not do: NFS locks only what is
// open for writing.
const rootLock = ".kydrive-lock"

var flock = syscall.Flock // tests replace it

// rootHold is what keeps other apps out of one sync folder. Somebody who tidies the folder can
// remove or replace the file in it, so there is a second lock that is in no folder: a name for
// the folder itself (rootName), which every app and session of this computer shares.
type rootHold struct {
	dir  *os.File          // open, so that the number of a removed folder is not given to another
	name *net.UnixListener // nil if someone else took it (nameTaken)
	file *os.File          // rootLock
}

func (h *rootHold) Close() error {
	if h.name != nil {
		h.name.Close()
	}
	if h.file != nil {
		h.file.Close()
	}
	return h.dir.Close()
}

// rootName is the abstract socket that stands for the folder, by its disk and number. The kernel
// frees it when its process ends.
func rootName(dir fs.FileInfo) string {
	st := dir.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("@kydrive-folder-%x-%x", uint64(st.Dev), st.Ino)
}

// takeName takes the folder's name, or says that another app of this user has it. Any user of
// this computer can take any name: one that is another user's stops nothing, and the file, which
// that user cannot open, decides alone.
func takeName(dir fs.FileInfo) (*net.UnixListener, error) {
	name := rootName(dir)
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: name, Net: "unix"})
	if errors.Is(err, syscall.EADDRINUSE) {
		if other, err := nameOwner(name); err == nil && other != os.Getuid() {
			return nil, nil
		}
		return nil, syscall.EWOULDBLOCK
	}
	if err != nil {
		return nil, err
	}
	go func() { // nameOwner of another app connects
		for {
			c, err := l.Accept()
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err == nil {
				c.Close()
			}
		}
	}()
	return l, nil
}

// nameOwner is the user whose process has the abstract socket name; a variable for tests.
var nameOwner = func(name string) (int, error) {
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return 0, err
	}
	defer unix.Close(fd)
	if err := unix.Connect(fd, &unix.SockaddrUnix{Name: name}); err != nil {
		return 0, err
	}
	who, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return 0, err
	}
	return int(who.Uid), nil
}

// holdRoot keeps other apps out of a sync folder for as long as this core runs. KyDrive and
// Krotri Drive use different folders, but a link can lead both to one. Without a certain lock
// nothing here is read or changed: the engine asks before every operation and again before each
// change of a file (engine.Hold). A folder that does not exist has nothing to protect; a pass
// makes it before it asks.
func (d *daemon) holdRoot(dir string) error {
	d.rootMu.Lock()
	defer d.rootMu.Unlock()
	if d.ended {
		return errEnded
	}
	at, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // what was held there stays held: an operation may be at work in it
	}
	if err != nil {
		return noLock(err)
	}
	held := d.rootLocks[dir]
	if held != nil {
		ours, err := held.dir.Stat()
		if err != nil || !os.SameFile(ours, at) {
			held = nil // another folder is there now
		} else if now, err := os.Lstat(filepath.Join(dir, rootLock)); err == nil && same(held.file, now) {
			return nil
		}
	}
	if held != nil {
		// The file was removed or replaced. The folder's name stays taken, and the old file
		// locked, until the new one is.
		file, err := lockFile(held.dir)
		if err != nil {
			return noLock(err)
		}
		held.file.Close()
		held.file = file
		return nil
	}
	h, err := takeRoot(dir)
	if err != nil {
		return noLock(err)
	}
	if d.rootLocks == nil {
		d.rootLocks = map[string]*rootHold{}
	}
	if old := d.rootLocks[dir]; old != nil {
		d.leftLocks = append(d.leftLocks, old)
	}
	d.rootLocks[dir] = h
	return nil
}

// letGo gives up the folders that are not at their path any more, so that a disk pulled with one
// can come back. Caller holds d.work: an operation that began in one may still change it.
func (d *daemon) letGo() {
	d.rootMu.Lock()
	defer d.rootMu.Unlock()
	for dir, h := range d.rootLocks {
		if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
			h.Close()
			delete(d.rootLocks, dir)
		}
	}
	for _, h := range d.leftLocks {
		h.Close()
	}
	d.leftLocks = nil
}

func same(f *os.File, now fs.FileInfo) bool {
	ours, err := f.Stat()
	return err == nil && os.SameFile(ours, now)
}

func takeRoot(dir string) (*rootHold, error) {
	fd, err := unix.Open(dir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	h := &rootHold{dir: os.NewFile(uintptr(fd), dir)}
	fi, err := h.dir.Stat()
	if err == nil {
		h.name, err = takeName(fi)
	}
	if err == nil {
		h.file, err = lockFile(h.dir)
	}
	if err != nil {
		h.Close()
		return nil, err
	}
	return h, nil
}

// lockFile locks the file rootLock in the open folder dir, making it if need be.
func lockFile(dir *os.File) (*os.File, error) {
	fd, err := unix.Openat(int(dir.Fd()), rootLock, unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	if err := flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), rootLock), nil
}

func noLock(err error) error {
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return errRootUsed
	}
	var no syscall.Errno // without the path: the status shows this
	errors.As(err, &no)
	return fmt.Errorf("%w (%v)", errRootLock, no)
}
