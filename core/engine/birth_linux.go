package engine

import (
	"io/fs"

	"golang.org/x/sys/unix"
)

// birth is when the file at p was made, 0 when its disk does not say.
func birth(p string, _ fs.FileInfo) int64 {
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, p, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BTIME, &st); err != nil || st.Mask&unix.STATX_BTIME == 0 {
		return 0
	}
	return st.Btime.Sec*1e9 + int64(st.Btime.Nsec)
}
