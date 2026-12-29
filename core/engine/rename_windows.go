package engine

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// renameNew moves src to dst only while nothing is at dst. MoveFile, unlike os.Rename, never
// replaces, and fails whole. A link and a removal would not: a file open elsewhere can be
// linked but then neither of its names removed.
func renameNew(src, dst string) error {
	from, err := syscall.UTF16PtrFromString(src)
	if err != nil {
		return err
	}
	to, err := syscall.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}
	if err := syscall.MoveFile(from, to); errors.Is(err, fs.ErrExist) {
		return fs.ErrExist
	} else if err != nil {
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
	}
	return nil
}

// renameInformation is FILE_RENAME_INFORMATION, with room for the longest name.
type renameInformation struct {
	replace bool
	root    windows.Handle
	length  uint32 // of name, in bytes
	name    [windows.MAX_PATH]uint16
}

// renameNewTo is renameNew from the open folder dir to the open folder to, wherever those are by
// now: the file is opened in dir and renamed through that handle, so nothing is looked up by a
// path. A link is moved itself. What cannot be opened for it (open elsewhere) stays.
func renameNewTo(dir *os.Root, name string, to *os.Root, dst string) error {
	fail := func(err error) error {
		if st, ok := err.(windows.NTStatus); ok {
			err = st.Errno()
		}
		if errors.Is(err, fs.ErrExist) {
			return fs.ErrExist
		}
		return &os.LinkError{Op: "rename", Old: filepath.Join(dir.Name(), name), New: filepath.Join(to.Name(), dst), Err: err}
	}
	if !filepath.IsLocal(name) || name != filepath.Base(name) || !filepath.IsLocal(dst) || dst != filepath.Base(dst) {
		return fail(fs.ErrInvalid)
	}
	t, err := to.Open(".")
	if err != nil {
		return err
	}
	defer t.Close()
	file, err := openIn(dir, name, windows.DELETE|windows.SYNCHRONIZE, 0)
	if err != nil {
		return fail(err)
	}
	defer windows.CloseHandle(file)
	if testBeforeMove != nil {
		testBeforeMove()
	}
	name16, err := windows.UTF16FromString(dst)
	if err != nil {
		return fail(err)
	}
	info := renameInformation{root: windows.Handle(t.Fd()), length: uint32(len(name16)-1) * 2}
	if len(name16) > len(info.name) {
		return fail(windows.ERROR_FILENAME_EXCED_RANGE)
	}
	copy(info.name[:], name16)
	if err := windows.NtSetInformationFile(file, &windows.IO_STATUS_BLOCK{}, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), windows.FileRenameInformation); err != nil {
		return fail(err)
	}
	return nil
}

// renameRandom is never needed here: every disk has renameNewTo.
func renameRandom(dir *os.Root, name string, to *os.Root, dst string) error {
	return renameNewTo(dir, name, to, dst)
}

// testBeforeMove, set only by tests, runs once the file is open, right before it is moved.
var testBeforeMove func()

// removeFolder removes the empty folder name in the open folder dir if it is the one of was. It is
// opened, never through a link, checked and removed through that one handle, so what takes its name
// meanwhile is not touched.
func removeFolder(dir *os.Root, name string, was fs.FileInfo) error {
	p := filepath.Join(dir.Name(), name)
	fail := func(err error) error {
		if st, ok := err.(windows.NTStatus); ok {
			err = st.Errno()
		}
		return &fs.PathError{Op: "remove", Path: p, Err: err}
	}
	h, err := openIn(dir, name, windows.DELETE|windows.SYNCHRONIZE|windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES, windows.FILE_DIRECTORY_FILE)
	if errors.Is(err, windows.STATUS_NOT_A_DIRECTORY) {
		return errNoFolder
	} else if err != nil {
		return fail(err)
	}
	f := os.NewFile(uintptr(h), p)
	defer f.Close()
	if now, err := f.Stat(); err != nil {
		return err
	} else if !now.IsDir() { // a link
		return errNoFolder
	} else if !os.SameFile(now, was) {
		return errSwapped
	}
	flags := uint32(windows.FILE_DISPOSITION_DELETE | windows.FILE_DISPOSITION_POSIX_SEMANTICS | windows.FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE)
	err = windows.NtSetInformationFile(h, &windows.IO_STATUS_BLOCK{}, (*byte)(unsafe.Pointer(&flags)), uint32(unsafe.Sizeof(flags)), windows.FileDispositionInformationEx)
	switch err {
	case nil:
		return nil
	case windows.STATUS_INVALID_INFO_CLASS, windows.STATUS_INVALID_PARAMETER, windows.STATUS_NOT_SUPPORTED: // FAT, or an old Windows
		if err := f.Chmod(0o700); err != nil { // a read-only one would stay
			return err
		}
		yes := byte(1)
		err = windows.NtSetInformationFile(h, &windows.IO_STATUS_BLOCK{}, &yes, 1, windows.FileDispositionInformation)
	}
	if err != nil {
		return fail(err)
	}
	return nil
}

// openIn opens name in the open folder dir, a link itself.
func openIn(dir *os.Root, name string, access, options uint32) (h windows.Handle, err error) {
	d, err := dir.Open(".")
	if err != nil {
		return 0, err
	}
	defer d.Close()
	name16, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return 0, err
	}
	at := &windows.OBJECT_ATTRIBUTES{RootDirectory: windows.Handle(d.Fd()), ObjectName: name16, Attributes: windows.OBJ_CASE_INSENSITIVE}
	at.Length = uint32(unsafe.Sizeof(*at))
	err = windows.NtCreateFile(&h, access, at, &windows.IO_STATUS_BLOCK{}, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
		windows.FILE_OPEN_REPARSE_POINT|windows.FILE_OPEN_FOR_BACKUP_INTENT|windows.FILE_SYNCHRONOUS_IO_NONALERT|options, 0, 0)
	return h, err
}
