//go:build linux && krotri && !ky

package brand

// Krotri Drive on Linux is an app of its own beside KyDrive and shares nothing with it
// (linux/packaging/apps.json).
const (
	State   = "krotri-drive"
	Folder  = "Krotri Drive"
	Keyring = "Krotri Drive"
	Core    = "krotri-drive-sync"
)
