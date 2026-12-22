# Troubleshooting

- **Nothing syncs:** check core status, pause state, workspace selection, network access and server compatibility.
- **Syncing stopped because the server's certificate changed:** the new certificate was not signed by the server's identity key (the server has no `KYDRIVE_TLS_CERT_FILE`, or something between you and the server presented its own certificate). Ask the operator to check the server's certificate setup, then sign in again: it succeeds only once the server vouches for its certificate. If Sign in again is refused with "Unlink, then link again", the only way back is to unlink this computer and link it again from a network you trust. Your files stay on disk, but you choose its workspaces again, and they sync into new folders beside the old ones.
- **Keyring error:** unlock/start the OS keyring service and wait for automatic recovery. The daemon remains available, but Sign in again waits until the existing credential can be read safely. Restore a missing credential from the OS keyring if possible; otherwise explicitly unlink and link again, keeping local files and choosing workspaces afresh. Do not put the token in a configuration file as a workaround.
- **Conflict copy appears:** compare it with the server version before deleting either one.
- **A workspace says "Access … is being checked; syncing is paused":** the server no longer lists it. Its files stay, and its local edits wait to upload. If the workspace still refuses access after about 15 minutes of the app running, its synced copies are removed and unuploaded edits go to `~/KyDrive/Unsynced/`. Check the workspace's grants. A server error, an unreachable server, or a server that cannot confirm which account this computer is signed in as never removes anything.
- **Files appear in `~/KyDrive/Unsynced/` after the server was restored from a backup:** the restored server no longer had them, or had a different version. They are not deleted and not uploaded again; compare them with the workspace and put back what is still needed. A file listed as "waiting" could not be settled yet, often because it or `Unsynced/` cannot be written: nothing is sent for it until then.
- **A file is listed as "waiting" and is now called `.kydrive-aside-…`:** the app was interrupted while removing the file, or another program changed it at that moment, and the disk cannot rename it back safely (a network folder over NFS, or an exFAT or FAT disk on a Mac). Nothing is lost: the file keeps its content, and the rest of the workspace syncs. The list names the folder, the real name and the `.kydrive-aside-…` name. To get the file back:
  1. Open that folder and show hidden files: press Command-Shift-. (period) in Finder on a Mac, or Ctrl-H in most Linux file managers.
  2. If there is no file with the real name, rename the `.kydrive-aside-…` file to the real name. It then uploads as your edit. Do not delete it: that counts as deleting the file.
  3. If there is already a file with the real name, usually a newer version from the server, compare the two. To keep both, give the `.kydrive-aside-…` file a new name. If you do not need it, delete it.

  Do this before you move or rename the folder yourself. If you already moved it, the app names the file in its new place and sends nothing for that workspace until you rename the file.
- **Files vanish after access changes:** check workspace grants and `~/KyDrive/Unsynced/` for edits that had not uploaded.
- **Browser approval has no effect:** confirm that the intended core is running and linked to the same server origin.
- **A large delete waits:** inspect the pending delete confirmation and the local cause before approving it.
- **A computer link was revoked:** select that account and use its existing Link form. Approve the same identity on the saved server; its certificate must still match the saved pin or a signed successor. The core deletes the revoked token/signing key but keeps a pin-only keyring record. If the keyring is unavailable, unlock it and wait for recovery before retrying. Explicit Unlink removes the pin too and requires choosing workspaces afresh.

## Reporting a problem

When reporting a problem, include the product version, platform, failed task and a redacted error. Exclude pairing links, device secrets, recovery codes, custodian shares and private content.
