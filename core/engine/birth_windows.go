package engine

import (
	"io/fs"
	"os"
	"syscall"
)

// birth is when the file at p was made, 0 when its disk does not say.
func birth(_ string, fi fs.FileInfo) int64 {
	if st, ok := fi.Sys().(*syscall.Win32FileAttributeData); ok {
		return st.CreationTime.Nanoseconds()
	}
	return 0
}

// openedBirth is birth of the open folder f.
func openedBirth(f *os.File, _ fs.FileInfo) int64 {
	var info syscall.ByHandleFileInformation
	if syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &info) != nil {
		return 0
	}
	return info.CreationTime.Nanoseconds()
}
