//go:build !linux || ky || !krotri

package brand

// What this app calls its state folder, its sync folder, its keyring entries and the core program. Installed copies
// of KyDrive depend on them; they are not names to rebrand.
const (
	State   = "kydrive"
	Folder  = "KyDrive"
	Keyring = "KyDrive"
	Core    = "kydrive-sync"
)
