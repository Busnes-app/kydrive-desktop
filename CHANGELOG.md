# Changelog

## Unreleased

- When the server says that this computer's synced files are to be removed, the app asks again by two routes, each on a new connection, and removes files only if both repeat it. Any other answer, or none, keeps every file, and it asks again at the next pass. This needs a server of 0.6.0.1 or later; with an older one the files stay.
- A removal of synced files touches only the folder the files were synced in, and reaches everything in it through that one open folder. If the folder is not there (a disk is disconnected), or another is in its place (an empty mount point, a copy of the whole folder), nothing in it changes: the app says so, also after a restart, and removes the files when the folder is back. **Keep the files** ends the wait, and after 365 days it ends by itself; the files then stay. If the app can't recognise a folder for certain (its disk records no creation times or no folder IDs, or no pass has recorded the folder since the update), it leaves the files and asks you to delete them yourself. Edits that never uploaded still go to `Unsynced/`. Unlinking with "remove files" says so first and changes nothing then. `Status` gains `FilesWait`, and `KeepFiles` is a new call.
- A removal that an older release had begun and not finished is not continued after the update, since one answer had been enough for it: the files that are left stay. If the computer still has its link, the server is asked again. An older release would continue one recorded by this release, so don't go back while the app says that files wait to be removed.
- A download that a proxy, a gateway or an unknown answer refuses is tried again later. Before, any JSON 403 or 404 counted as "the file is gone", and the file was missing until it changed on the server. Only KyDrive's own refusal counts now.
- While the account's organization is not active, syncing stops with that message and goes on by itself afterwards. Before, a file that was being uploaded or deleted was reported as refused, and one that was being downloaded could be missing until it changed on the server.
- A disk that is disconnected while its folder is being scanned no longer makes files read as deleted. Before anything is deleted on the server, the core checks that each missing item is really gone from a folder it can read, and before each delete that the workspace folder is still the one the scan began in; otherwise nothing more is deleted in that pass. If another folder is in the place of the workspace folder, such as an empty mount point, or of a synced folder in it, nothing in it is sent, neither deletes nor new or changed files, and what the server changes on files in it waits as well, until you have answered; nothing waits any more once the disk is back. If the workspace folder itself is missing, the app says so and asks for the disk (`Status`: `HeldMissing`). A folder with everything in it and the same content is a copy and does not ask. Some apps save a document as a new folder: if a file is missing or changed in it, that asks too. If you refuse, the server's files come back, and changed ones stay beside them as conflict copies. Files deleted in the usual way still go without a question.
- A confirmation of held deletes is for exactly the files that were shown, in exactly the folders they were missing from. If others went missing before the answer, it is refused and asked again; files that go missing after it are not covered, and in a replaced folder neither is a file that was still being written, or is changed later, before that folder has been taken over: that is asked about too. If the workspace folder itself was missing, on a disk that has no safe way to move a folder (NFS; exFAT or FAT on macOS) or no folder IDs, the confirmation is asked once more. `ConfirmDeletes` takes the `Question` that `Status` gives as `HeldQuestion`. On the first pass after the upgrade the core has not recorded the folder yet, so if files are missing then, it asks, however few; a confirmation that was pending is asked again. The state database gains the tables `questions` and `question_items`; an older release ignores them and asks again.
- A synced copy that an interrupted removal (a crash or a forced quit while a workspace was being removed) left with a `.kydrive-aside-…` name gets its real name back at the next pass, or is kept in `Unsynced/` under its real path if that name is taken; before, it could upload under the aside name while the real file read as deleted. Such names are never uploaded. One left by an earlier version, without a record, is moved once to `Unsynced/` as `recovered-1` (with its file type's extension when it can be told) and listed. Putting a copy back never replaces a file saved at that name meanwhile, and a move that fails leaves no second copy. On a disk that offers no safe way to move a file (NFS; exFAT or FAT on macOS), a file that should go to `Unsynced/` stays where it is, the app names it, and each pass tries again; moving it by hand settles it. If that is a copy an interrupted removal left with a `.kydrive-aside-…` name, it keeps that name and its content, the app lists it as waiting with its folder and both names, nothing is sent or deleted for it, and the rest of the workspace syncs; renamed back by hand, it uploads as an edit (see Troubleshooting). Several such copies of one file are all named. If the disk of the sync folder is not connected when the app looks for such a copy (also when an empty folder is left at its path), the record of its real name stays, that workspace does not sync and the app asks for the disk; if it is not coming back, a folder named `kydrive-gone` in the sync folder ends the wait. While a copy is set aside, the sync folder holds a small file `.kydrive-root` that tells it from another folder at the same path. A workspace that is unchosen, lost, unlinked or wiped while such a copy cannot be reached yet (its folder moved away with a link in its place, `Unsynced/` not writable) keeps its record until a later pass has recovered the file; the app says to put the folder back, or to delete the link if it is not coming back. Until then a new link waits. A removal finished later keeps its reason: after lost access, whatever is left then goes to `Unsynced/` and nothing is deleted; only an unchoose still deletes unchanged copies.
- A workspace the server stops listing is no longer removed at once. If a second list also leaves it out, syncing for it pauses, every file stays, and the app shows that access is being checked, with how many local edits have not uploaded. Its synced copies are removed only after the core has counted 15 minutes (plus up to 2 random minutes) of absence, and only if both lists of that pass leave it out, the workspace itself refuses with KyDrive's own answer, and the server confirms this computer's account. A timeout, a server error, a proxy's answer, an unconfirmed or different account keeps everything; a computer linked before the server could name its account records it at the next contact and is checked from then on. Edits that never uploaded still go to `Unsynced/`. A successful request to the workspace ends the pause. The count uses the computer's monotonic clock, at most 90 seconds per pass: setting the clock or sleeping does not shorten it, and it survives a restart. A revoke from the server, with or without wipe, still acts at once. A server whose change feed has gone back (restored from a backup) now gets a fresh snapshot, keeping local edits; nothing synced is deleted or overwritten by it: files the restored server lacks, or has in a different version, move to `Unsynced/` with a notice. One that cannot move there yet (open elsewhere, no permission) is kept until it can, across restarts, and nothing is sent for it until then: an edit, rename or delete of it is listed as waiting. A snapshot that was cut off is taken again. A 410 answer that is not KyDrive's own no longer leads to a snapshot. No account, key or configuration change; the state database gains a `lost:<workspace>` entry while a workspace is paused, a `headback:<workspace>` entry while such a snapshot is unfinished, and a `head_back` column on its items; an older release ignores them.
- Going back to an older release brings back immediate removal of a workspace that is missing from one list. Go back only when no notice about a server that went back to an earlier state is open (a file listed as waiting, or one that could not move to `Unsynced/`): an older release does not know that such a file must be kept.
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
