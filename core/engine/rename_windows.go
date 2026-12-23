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
	d, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	t, err := to.Open(".")
	if err != nil {
		return err
	}
	defer t.Close()
	src, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return fail(err)
	}
	at := &windows.OBJECT_ATTRIBUTES{RootDirectory: windows.Handle(d.Fd()), ObjectName: src, Attributes: windows.OBJ_CASE_INSENSITIVE}
	at.Length = uint32(unsafe.Sizeof(*at))
	var file windows.Handle
	if err := windows.NtCreateFile(&file, windows.DELETE|windows.SYNCHRONIZE, at, &windows.IO_STATUS_BLOCK{}, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
		windows.FILE_OPEN_REPARSE_POINT|windows.FILE_OPEN_FOR_BACKUP_INTENT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0); err != nil {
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

// testBeforeMove, set only by tests, runs once the file is open, right before it is moved.
var testBeforeMove func()

// removeFolder removes the empty folder name in the open folder dir.
func removeFolder(dir *os.Root, name string) error {
	if fi, err := dir.Lstat(name); err != nil {
		return err
	} else if !fi.IsDir() {
		return errNoFolder
	}
	return dir.Remove(name)
}
