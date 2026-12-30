//go:build !linux

package main

// Only Linux has two apps (core/brand).
func (d *daemon) holdRoot(string) error { return nil }

func (d *daemon) letGo() {}

type rootHold struct{}

func (*rootHold) Close() error { return nil }
