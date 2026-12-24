# Linux and Android compared

The [Android app](https://github.com/Busnes-app/KyDrive-for-Android) reads the server directly and
keeps no copy. The Linux app syncs: it works on the copy in `~/KyDrive`, so everything below also
works offline. "Needs a server call" means the sync core has no such call today.

| Function | Linux | Notes |
|---|---|---|
| Sign in with Krotri Account | Done | In the browser, in the separate Krotri Drive app |
| Link to a self-hosted server | Done | In the browser, by address; Android scans a code |
| Several accounts at once | Done | Android holds one |
| Browse workspaces and folders | Done | Workspaces you chose to sync |
| Show size, date and permission | Partial | Size, date and "you can only read"; not the role's name |
| Sync state of each item | Done | Not on Android |
| Sort and search in a folder | Done | Android sorts by name only |
| Open a file in another app | Done | Saved edits sync back; on Android they do not |
| Share with another app | Partial | Through the system's app list, one file at a time, read-only; the portals have no share sheet |
| Save a copy elsewhere | Partial | The files are already on the device; there is no "Save to" action |
| Add files | Done | Several at once, through the system's file chooser |
| Rename and delete | Done | A delete goes to the server's trash |
| Undo a delete, list and restore trash | Missing | Needs a server call; use the web app |
| Move | Done | Within one workspace; not on Android |
| New folder | Missing | Make it in `~/KyDrive` or the web app; it syncs |
| Files and folders shared directly with you | Missing | Needs a server call; only workspaces sync |
| Encrypted workspaces | Missing | Listed, with a notice that this app cannot read them. One that was chosen before it was encrypted stops syncing; its files stay. The hosted Krotri service stores only encrypted files, so none of its workspaces sync yet |
| Conflict copies and kept edits | Done | Not on Android |
| Appearance | Done | Six themes, light, dark or system |
| App lock with PIN or fingerprint | Missing | The device's own lock protects the files |
| Hide the screen from screenshots | Missing | Linux desktops offer apps no such setting |
| Demo mode | Missing | |
| Unlink, and wipe on revoke | Done | Edits that never uploaded are kept |
