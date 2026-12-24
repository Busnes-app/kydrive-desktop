//go:build !darwin && !linux && !windows

package engine

import (
	"io/fs"
	"os"
)

func birth(string, fs.FileInfo) int64 { return 0 }

func openedBirth(*os.File, fs.FileInfo) int64 { return 0 }
