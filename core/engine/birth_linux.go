package engine

import (
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

// birth is when the file at p was made, 0 when its disk does not say.
func birth(p string, _ fs.FileInfo) int64 {
	return statxBirth(unix.AT_FDCWD, p, unix.AT_SYMLINK_NOFOLLOW)
}

// openedBirth is birth of the open folder f.
func openedBirth(f *os.File, _ fs.FileInfo) int64 {
	return statxBirth(int(f.Fd()), "", unix.AT_EMPTY_PATH)
}

func statxBirth(dir int, p string, flags int) int64 {
	var st unix.Statx_t
	if err := unix.Statx(dir, p, flags, unix.STATX_BTIME, &st); err != nil || st.Mask&unix.STATX_BTIME == 0 {
		return 0
	}
	return st.Btime.Sec*1e9 + int64(st.Btime.Nsec)
}
