# Changelog

## Unreleased

- **Linux: this app is KyDrive again**, with the KyDrive name and icon and the Busnes theme. Version 0.7.3 showed it as Krotri Drive. It is the same installation: application ID, `~/KyDrive`, link, saved credentials and Start at login stay, and nothing needs to be done. Krotri Drive for Linux becomes a separate app with its own ID (`com.krotri.drive`), folders (`~/Krotri Drive`) and keyring entries. It is not released yet; the entries below marked "Krotri Drive for Linux" are about it.
- macOS: new icon and the Krotri Heather theme. Heather replaces Busnes as the default, Keystone replaces Ocean and Damson replaces Ky. If you used Busnes, your light or dark choice is kept; Ocean and Ky become Heather, following the system. Krotri Drive for Linux has the same icon and themes.
- Linux: a second app that a link leads to the same sync folder does not start, so two apps never sync one folder. The lock is a small hidden file, `.kydrive-lock`, in `~/KyDrive` and `~/KyDrive Accounts`. If the file system refuses the lock, nothing is synced: the app shows that its sync core is not running, and the reason is in the core's log. Leave the file there; deleting it does no harm.
- Krotri Drive for Linux: its programs are `krotri-drive` and `krotri-drive-sync`. KyDrive keeps `kydrive-desktop` and `kydrive-sync`.
- Building on Linux: `KY_BRAND` in CMake and `scripts/flatpak.sh` now defaults to `ky`, and `go build` without a tag builds KyDrive's core. Use `KY_BRAND=krotri` and `-tags krotri` for Krotri Drive.
- A workspace the server stops listing is no longer removed at once. If a second list also leaves it out, syncing for it pauses, every file stays, and the app shows that access is being checked, with how many local edits have not uploaded. Its synced copies are removed only after the core has counted 15 minutes (plus up to 2 random minutes) of absence, and only if both lists of that pass leave it out, the workspace itself refuses with KyDrive's own answer, and the server confirms this computer's account. A timeout, a server error, a proxy's answer, an unconfirmed or different account keeps everything; a computer linked before the server could name its account records it at the next contact and is checked from then on. Edits that never uploaded still go to `Unsynced/`. A successful request to the workspace ends the pause. The count uses the computer's monotonic clock, at most 90 seconds per pass: setting the clock or sleeping does not shorten it, and it survives a restart. A revoke from the server, with or without wipe, still acts at once. A server whose change feed has gone back (restored from a backup) now gets a fresh snapshot, keeping local edits; nothing synced is deleted or overwritten by it: files the restored server lacks, or has in a different version, move to `Unsynced/` with a notice. One that cannot move there yet (open elsewhere, no permission) is kept until it can, across restarts, and nothing is sent for it until then: an edit, rename or delete of it is listed as waiting. A snapshot that was cut off is taken again. A 410 answer that is not KyDrive's own no longer leads to a snapshot. No account, key or configuration change; the state database gains a `lost:<workspace>` entry while a workspace is paused, a `headback:<workspace>` entry while such a snapshot is unfinished, and a `head_back` column on its items; an older release ignores them.
- Going back to an older release brings back immediate removal of a workspace that is missing from one list. Go back only when no notice about a server that went back to an earlier state is open (a file listed as waiting, or one that could not move to `Unsynced/`): an older release does not know that such a file must be kept.
- Linux: the app now fits phones (Plasma Mobile and Phosh) as well as desktops, in one package. In a small window everything is one column of touch-sized controls and every action is on the page, so nothing needs the tray. Without a tray the app opens its window when started; closing it keeps syncing, opening the app again brings it back, and the window has a Quit action. Start at login starts it without a window.
- Krotri Drive for Linux: the Heather theme, following the system's light or dark, the Krotri Drive icon, and the EULA and Privacy Policy links above the line at the end of the page. Both Linux apps: a desktop that reports no light or dark preference now follows its own window colour instead of always dark.
- Krotri Drive for Linux: **Sign in with Krotri Account** is the first choice when linking. **Use a self-hosted server** below it asks for an address. An address at `krotri.app` is refused there, in both Linux apps, so nobody types a Krotri password into the wrong form. Accounts that are already linked are not affected.
- Linux: a file browser. Under **Files**, open a synced workspace to see its folders and files with the sync state of each, sort them, search by name, open a file, share it with another app, add files, and rename, move or delete. A delete asks first and goes to the server's trash; anything in it that never uploaded moves to `Unsynced/`. It shows the copy on this device and works offline. `docs/PARITY.md` compares it with the Android app.
- Linux: an encrypted workspace says that this app cannot read or sync it, instead of looking like an ordinary one.
- Linux: on a server that stores only encrypted files, as the hosted Krotri Account service does, every workspace now says that this app cannot read or sync it; before, one could be chosen and every upload was refused. The app also refuses to add, rename, move or delete in an encrypted workspace before it changes anything here.
- Linux: when the selected account changes or goes, everything it showed goes too: its open folder, search text, menus and dialogs, a typed address, the desktop's own file dialogs and its notifications. Notifications now come from the app itself instead of its tray icon, so phones without a tray show them.
- Linux: dialogs no longer resize while opening on Kirigami 6.24 (Ubuntu 26.04), and the notice about deleted files reads correctly for one file. The icon is exactly square.
- A file that takes a free name (one added or moved in the file browser, a conflict copy, one kept in `Unsynced/`, a download) can no longer replace another that takes the same name at that moment. On every OS.
- KyDrive for Linux: an address at `krotri.app` is refused when typed, as in the Krotri build.
- Linux: after an update the app always shows its own new screens. Qt kept the compiled ones of the version before and, in a Flatpak, could not tell them apart.
- A download or a new folder is on the disk for good before it is recorded as synced. After a power cut the record could be there without the file, which looked like a delete. On every OS except Windows, which cannot do this for a folder.
- An error repeats only KyDrive's own texts; any other text in an answer is left out and the number shown. Answers have a maximum size, and an upload stops at an offset the file does not have. The state folder is closed to other users also when it existed before.
- Linux: a desktop notification no longer names files or workspaces, because it can appear on a locked screen. It says that something needs your attention; the text is in the window under **Notices**, which lists the last five and has **Clear notices**.
- Unlinking says so when the server could not be told and still lists this device, or when the keyring did not delete the saved sign-in yet. The app keeps trying to delete it. Before, the unlink looked complete. On every OS; macOS and Windows show it as an error message although the unlink itself worked.
- A keyring that does not answer no longer blocks the app without end: a request has 30 seconds, and a sign-in that is stored after that is removed again. On every OS.
- A rename or a delete that the server answers with an error of its own (or not at all) stays as it is here and is settled at the next contact. Before, a renamed file could come back as a conflict copy of itself. On every OS.
- A file added in the file browser is on the disk for good before the app calls it added.
- Linux: adding, renaming, moving, deleting, choosing workspaces and unlinking with file removal also refuse a folder that another app is syncing. A new sync folder is locked before the first file goes into it.
- Linux: texts say "this phone" on a phone, and "this device" where the kind of device is not certain, instead of "this computer". A device name that is not known is now "device" on Linux.
- Linux: the packaged core talks https only; the plain-http path for a server on the same machine, used in development, is left out of the Flatpak. A renamed file is recorded as synced at once instead of being checked again.
- The core has new local calls for the file browser (`Files`, `FilePath`, `AddFile`, `MoveFile`, `DeleteFile`). The macOS and Windows apps do not use them and are unchanged. No server, account, key or configuration change; the state database gains a `reader:<workspace>` entry that older releases ignore.
- Linking: the browser page that confirms the link always loads completely; before, it could show a connection error although the link had worked.

## 0.7.3 — 2026-12-21

- First release since 0.6.0; it also ships every change listed under 0.6.1 to 0.7.2, which were not released on their own. Upgrading from 0.6.0 keeps `~/KyDrive`, the link and Start at login: the app now shows as Krotri Drive, and the existing link migrates to the new account storage once the server confirms its identity, so leave it connected for one successful sync. The updated shell replaces a running 0.6.0 core; if it says an older KyDrive is still running, log out and back in once. Flatpak bundles do not update themselves: install the new `KyDrive-linux.flatpak` the same way as before.
- Refresh Go dependencies: `github.com/Busnes-app/ky-primitives` `v0.14.0` and `github.com/zalando/go-keyring` `v0.2.9`. All native version fields and the macOS build counter move together. No database, account, key or configuration change.

## 0.7.2 — released in 0.7.3

- Build with Go 1.27.5, which fixes Go 1.27.4 standard-library vulnerabilities reported by `govulncheck`. All native version fields and the macOS build counter move together. No database, account, key or configuration change.

## 0.7.1 — released in 0.7.3

- Drain test-owned client idle pools before switching the TLS fixture leaf; keep live pooling and the strict pin/no-request assertions while avoiding a Windows/macOS socket-close race. Runtime TLS behavior is unchanged.

- Refresh SQLite to `v1.63.0`, preserving its upstream-required libc `v1.80.1` and coupled runtime dependencies. All native version fields and the macOS build counter move together. No database, account, key or configuration migration is required.

## 0.7.0 — released in 0.7.3

- The app shows as Krotri Drive on every OS: window, menu bar and tray, notifications, dialogs, core messages, the link page, the Linux desktop entry, AppStream and systemd unit, the macOS bundle name and the Windows package name. The name comes from ky-ui's `brand-build.json` through `scripts/brand.py`. Bundle and package IDs, binaries, `~/KyDrive`, the keyring service and the startup entries are unchanged, so upgrades keep their data, sign-in and Start at login.

- Drain test-owned client idle pools before switching the TLS fixture leaf; keep live pooling and the strict pin/no-request assertions while avoiding a Windows/macOS socket-close race. Runtime TLS behavior is unchanged.

- Accept complete matching hosted identities without a legacy local user ID, preserving strict issuer/subject/organization checks and account storage through upgrades.
- Keep the Linux Add account form in add mode after approval fails, so retry cannot accidentally relink the selected account.

- Keep the previous sign-in credential intact until a replacement commits, and recover interrupted keyring cleanup without changing account folders or workspace choices.

- Restore selected revoked accounts through their existing Link form, preserving folders/workspaces and enforcing the original identity and certificate pin. Explicit Add account stays separate; revoked tokens/signing keys are replaced by pin-only keyring records.

- Treat legacy server hostname case and default ports as the same account, preserving the original keyring migration source, sync folder and storage selector.

- Finish activation once its credential pointer is committed, even if retiring the previous item fails. Retry pending cleanup without restart and reserve the old slot until cleanup completes.

- Re-add migrated accounts in their original database and sync folder, preserving the storage selector, state and retained files.

- Preserve buffered TLS handshake bytes in the HTTPS proxy test fixture; keep strict pin-refusal and no-request assertions deterministic. Production transport behavior is unchanged.

- Reject duplicate identities across primary and added account linking before changing bindings or credentials; unlinking an inactive primary cannot delete another account’s link.

- Wait for saved credential recovery before signing in again when the OS keyring is unavailable.

- Refresh account workspaces and warning cursors consistently after adding an account or falling back when a selected account disappears.

- Keep older-core upgrades and linking after the last account removal working on Windows; automatically retry account migration when the OS keyring is temporarily unavailable.

- Bump all six version fields to 0.7.0 so each updated shell replaces an older single-account daemon.
- Isolate desktop accounts, credentials and state on shared KyDrive origins; add account selection, browser linking and removal to each shell, with idempotent legacy credential migration.

## 0.6.1 — released in 0.7.3

- TLS pin rollover regression tests replay the retired leaf's earlier signed statement, avoiding a wall-clock boundary flake while retaining pin and no-credential-leak assertions. Runtime TLS behavior is unchanged.

- Keep SQLite `v1.62.0` with its upstream-required libc `v1.80.1` and memory `v1.12.1`; defer independent updates of those runtime dependencies.

- Prepare application version `0.6.1` (from `0.6.0`) for the compatible dependency refresh. Rebuild or install the updated application; this version bump requires no additional data, account, key or configuration migration.
