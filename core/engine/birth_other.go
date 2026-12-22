//go:build !darwin && !linux && !windows

package engine

import "io/fs"

func birth(string, fs.FileInfo) int64 { return 0 }
