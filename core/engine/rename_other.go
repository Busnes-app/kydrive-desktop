//go:build !linux && !darwin && !windows

package engine

func renameNew(src, dst string) error { return claimRename(src, dst) }
