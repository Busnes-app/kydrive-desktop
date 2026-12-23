//go:build !linux

package main

import "os"

// Only Linux has two apps (core/brand).
func lockRoots(...string) ([]*os.File, error) { return nil, nil }
