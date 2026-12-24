# KyDrive Desktop

[![OpenSSF Best Practices](https://www.bestpractices.dev/projects/15938/badge)](https://www.bestpractices.dev/projects/15938)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/Busnes-app/kydrive-desktop/badge)](https://scorecard.dev/viewer/?uri=github.com/Busnes-app/kydrive-desktop)

Desktop sync client for Windows, macOS and Linux, named Krotri Drive on Windows and macOS and
KyDrive on Linux. A linked computer keeps the
workspaces you choose in `~/KyDrive`, works offline, and syncs edits both ways with your
KyDrive server.

- **Conflict handling.** A stale edit becomes a conflict copy beside the server's version.
  Losing access to a workspace, or a revoke that asks for a wipe, removes the synced copies
  but first moves anything that never uploaded to `~/KyDrive/Unsynced/`.
- **Credentials stay in the OS keyring** (Windows Credential Manager, macOS Keychain, the
  Secret Service on Linux), rather than plaintext client configuration. The keyring may persist encrypted data on disk; its protection depends on the OS and keyring setup.
- **Every request is signed.** Linking enrols a P-256 key with the server, which then refuses
  the token without a signature from it. The key is a software key held in the same keyring
  item as the token, not a non-exportable TPM or Secure Enclave key: whatever can read the
  keyring item gets both. A computer linked before signing keeps working unsigned until it
  links again.
- **The server's certificate is pinned.** Linking pins the TLS leaf key it met; from then on a
  connection to any other leaf fails before a request byte is sent, so an interceptor holding
  a certificate this computer trusts cannot read or alter file bytes. A renewed certificate is
  accepted only if the server's long-term identity key signed it for this host
  ([TLS key policy](docs/TLS-KEY-POLICY.md#tls-leaf-pinning)); otherwise syncing stops and
  Sign in again is refused too, leaving Unlink and Link again (files stay; workspaces are
  chosen again). A computer linked before pinning pins the leaf of its next successful sync.
- **Linking happens in your browser:** you sign in to Krotri Drive as usual and approve the
  computer. Revoke it any time from your Krotri Drive account page.

Requires KyDrive Server 0.4.3 or later, the first release with linked computers and the change
feed (milestone M7). Workspaces sync; files and folders shared with you individually (Shared with
me) do not.

## Install and link to your server

Install [KyDrive Server](https://github.com/Busnes-app/kydrive-server) first, provision an
everyday account through KyIdentity and grant it workspace access. This client is a sync
companion, not a standalone file server. The server must run KyDrive Server 0.4.3 or later;
older versions lack the linked-computer and change-feed APIs.

Download a package from [GitHub Releases](https://github.com/Busnes-app/kydrive-desktop/releases)
(see [Releases](docs/RELEASING.md#releases)), or build one from source using the
[building guide](docs/BUILDING.md#linux-app). Linux needs a working Secret
Service keyring; macOS uses Keychain and Windows uses Credential Manager.

- **Linux (desktop and phone):** `flatpak install --user KyDrive-linux.flatpak`; the KDE runtime comes from Flathub.
  The bundle does not update itself: install the next release's bundle the same way. Link by
  entering your server's address. A separate Krotri Drive app for Linux is in development and not
  released.
- **macOS 13+:** unzip `KyDrive-macos.zip`, move `KyDrive.app` to Applications and open it. A
  release that ships `KyDrive-macos-unsigned.zip` instead is not Developer ID signed: macOS
  blocks the first launch until you choose **Open Anyway** in System Settings → Privacy & Security.
- **Windows (x64 or arm64):** extract `KyDrive-windows-<arch>.zip` and start `KyDrive.exe`. It is
  unsigned, so SmartScreen asks first (**More info** → **Run anyway**). The unsigned MSIX installs
  only on Windows 11 or Server 2025, from an administrator PowerShell:
  `Add-AppxPackage -Path .\KyDrive_<version>_x64.msix -AllowUnsigned`.

Check a download against the release's `SHA256SUMS` (`sha256sum -c SHA256SUMS --ignore-missing`;
`shasum -a 256 -c` on macOS) and its build provenance with
`gh attestation verify <file> -R Busnes-app/kydrive-desktop`.
[Verifying releases](docs/VERIFYING-RELEASES.md) has the full check, including that the
attestation names the tagged commit, and how to rebuild the core and compare hashes.

### First-run verification

1. Start the native app and link it to your own HTTPS drive origin (on Linux: **Use a self-hosted server**).
2. Complete sign-in in the browser and approve the computer. Choose workspaces to sync.
3. Create a disposable file locally and confirm it appears on the server; edit it on the server and confirm the local update. Test offline/reconnect and a deliberate conflict before relying on synchronization.
4. Review conflicts and `~/KyDrive/Unsynced/`. It preserves pending uploads in the handled revocation/access-loss paths, but it is not an independent backup or protection from disk loss.

### Sync behavior and account lifecycle

Preserve your profile/state, chosen local folders and OS keyring during upgrades. Revoking
a computer or unlinking has deliberate local-copy behavior; review pending edits first.
Files kept when unlinking stay separate: newly selected workspaces use fresh folders, adding
` (2)` or another number when a name is already on disk. Retained files are never automatically
uploaded to the newly linked account.

**Sign in again** keeps the chosen workspaces after an expired credential, including when the account was renamed on an updated server. After upgrading, leave an existing linked app connected for one successful sync so it can record the server’s immutable account identity. Older servers without that account route still refuse Sign in again for links made before the client recorded an account; unlinking instead keeps local files and requires choosing fresh workspace folders as described above.

On macOS, local changes upload at startup and on the scan every 10 minutes. Server changes
are polled every 45 seconds. Windows and Linux also scan after filesystem activity.

A wipe pauses at a symlink, junction or Finder alias and reports that it is unfinished.
Restore the moved folder or remove the link, then let KyDrive retry; it does not follow the
link to delete files elsewhere. Unuploaded edits in a restored folder still go to `Unsynced`.

On an updated server, a colleague’s file change arriving while a local folder deletion is being sent makes the server refuse that deletion. The next sync pulls the change before deciding again. An older server cannot check that, so the app doesn't ask it to delete a folder: the deletion waits and is listed until the server is updated or you delete the folder in the web app.

### Real-server integration tests

The real-server script `scripts/smoke.sh` requires an actual compatible test server and
disposable account/data. Unit tests and fake-core shell tests are separate from this gate.
CI runs the full engine suite and the built-daemon smoke test against a pinned public
KyDrive server build in its `real-server` job. The smoke test uses a private D-Bus
session/keyring and disposable data to check linking, file-watcher uploads, token
custody, revocation/wipe, retained local edits and unlinking. Short private fixture
directories avoid Unix setup-socket path limits.

## Licence

MIT. See [LICENSE.txt](LICENSE.txt).

[![OctoCounts](https://api.octocounts.com/badge/Busnes-app/kydrive-desktop/branch/main)](https://octocounts.com/github/Busnes-app/kydrive-desktop/tree/main)

## Documentation

- [Building](docs/BUILDING.md) — the repository layout, running the sync core, and building the Linux, macOS and Windows apps. <a id="layout"></a><a id="build-and-run-the-core"></a><a id="linux-app"></a><a id="macos-app"></a><a id="windows-app"></a>
- [TLS key policy](docs/TLS-KEY-POLICY.md) — the core's TLS key floors, redirect refusal and what to check before upgrading. <a id="tls-key-policy-and-upgrading"></a>
- [Releasing](docs/RELEASING.md) — what a `v*` tag publishes and the six version fields to bump first. <a id="releases"></a>
- [Dependencies](docs/DEPENDENCIES.md) — every Go and NuGet dependency, its licence and why it is used. <a id="dependencies"></a>
- [Contributing](CONTRIBUTING.md) — how changes land, the test policy and the coding standard.
- [Verifying releases](docs/VERIFYING-RELEASES.md) — check a download's checksum and provenance, and rebuild the core to the same bytes.
- [Assurance case](docs/ASSURANCE-CASE.md) — threat model, trust boundaries, and why the security requirements are met.

## User manual

Read the [online manual](https://busnes.app/manuals/kydrive-desktop/) or browse its
[Markdown sources](docs/src/introduction.md).

Build and check it with `mdbook build docs` and `python3 docs/check-links.py`,
then open `docs/book/index.html`. The documentation workflow also provides a
downloadable `documentation-book` artifact.
