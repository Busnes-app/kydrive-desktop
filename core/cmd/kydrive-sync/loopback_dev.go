//go:build !httpsonly

package main

// loopbackHTTP lets development and test builds link to an http server on this machine. The
// Flatpak's core is built with -tags httpsonly, which leaves it out (loopback_release.go).
const loopbackHTTP = true
