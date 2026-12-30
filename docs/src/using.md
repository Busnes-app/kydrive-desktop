# Everyday tasks

## Add or switch accounts

Use **Add account**, enter the KyDrive address (in Krotri Drive for Linux, choose **Sign in with Krotri Account** or **Use a self-hosted server** first), and approve the link in your browser. Accounts on the same server stay separate, including accounts for different organizations. Select an account in **Accounts** before choosing its workspaces, pausing it, opening its folder or unlinking it. Every linked account continues syncing while another is selected.

Your original installation keeps `~/KyDrive` and its existing workspace choices. Added accounts use separate folders under `~/KyDrive Accounts`, named by an opaque account identifier. Use **Open folder** for the selected account. Its `Unsynced` folder keeps edits that never uploaded.

Existing origin-keyed credentials migrate automatically once the server confirms the account identity. The existing link, signing key and certificate pin stay intact. Older servers that supply only a local immutable user ID remain supported; servers with no immutable identity support the original single-account workflow only. Hosted servers must return KyIdentity issuer, subject and organization to qualify tenant-safe desktop sync.

## Everyday work

Open files under the chosen workspace in `~/KyDrive` with your normal applications. Offline work uploads when connectivity returns. macOS scans local changes at startup and every ten minutes; Linux and Windows also scan after filesystem activity. Server changes are polled. Check status before shutting down when you need a change to be durable on the server. Workspaces sync; individually shared files under Shared with me do not.

## Browse files on Linux

Under **Files**, choose a workspace to see its folders and files on this device. It works offline. Each item says whether it is synced, waiting to upload or download, only on this device because you can only read the workspace, or not synced because the server does not accept its name.

- Tap a file to open it in the system's app for it, or a folder to enter it. Edits you save there sync.
- The search field filters the open folder by name. **Sort** orders it by name, newest or largest.
- **Add files** copies files into the open folder.
- An item's menu has **Open**, **Share with another app**, **Rename**, **Move** and **Delete**. A share gives the other app a read-only view of that one file.
- **Delete** asks first. The item goes to the server's trash for everyone in the workspace; restore it in the web app. Anything in it that never uploaded moves to `Unsynced`.

New folders and the trash are not in this app; make a folder in `~/KyDrive` or the web app.

Encrypted workspaces are listed but cannot be chosen: this app cannot read or sync them yet. The hosted Krotri service stores only encrypted files, so this is true of every workspace there; a self-hosted server can have both kinds. Use Krotri Drive in your browser for them.

If a workspace you already sync becomes encrypted, it stops syncing. Its files stay on this device, and the app says how many edits stay here. Stop syncing it to move the files to `Unsynced`.

## On a Linux phone

Everything is on the app's page: scroll down to **App** for the folder, browser, pause, unlink, Start at login, Appearance and Quit. Closing the app keeps syncing; open it again to come back to the page. **Quit** closes the app itself.

## Conflicts and deletes

A stale edit becomes a conflict copy alongside the server version. Inspect both versions and merge deliberately. Review delete confirmations rather than assuming a large deletion was intentional.

## Pause and workspace choices

Pause suspends synchronization; it does not upload outstanding edits. Changing workspace selection or losing access can remove synced copies. When the server stops listing a workspace, syncing for it pauses, its files stay, and the app says that access is being checked and how many local edits have not uploaded. Its synced copies are removed only after about 15 minutes of the core running and finding it still missing, and only if the workspace itself refuses access and the server confirms this computer's account; if it answers again first, syncing simply resumes. Time the computer is asleep or the app is not running does not count. A revoke from the server acts at once. Edits that never uploaded are preserved under `~/KyDrive/Unsynced/`; inspect that folder after such a change.

## Unlink or revoke

Select the account, then use the client unlink operation or revoke the linked computer from KyDrive. Review unsynced work first. Other accounts keep their credentials, files and synchronization. Files stay unless you explicitly choose removal; re-adding that account preserves retained files and requires choosing its workspaces afresh. After server-side revocation, use Link for the selected account to approve the same server and identity again. Its folder, workspace choices and files stay with that account, and the saved certificate pin is still enforced. Add account remains a separate action for another identity. An optional server-requested wipe still removes synced copies while preserving unuploaded edits. If they are on a disk that is not connected, the app waits for it and says so; **Keep the files** ends that.
