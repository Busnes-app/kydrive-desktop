package engine

import (
	"io/fs"
	"syscall"
)

// birth is when the file at p was made, 0 when its disk does not say.
func birth(_ string, fi fs.FileInfo) int64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Birthtimespec.Nano()
	}
	return 0
}
