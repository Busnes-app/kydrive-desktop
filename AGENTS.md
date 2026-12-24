# DOX framework

- AGENTS.md files are binding work contracts for their subtrees.
- Before editing, read this file and every AGENTS.md on the path to each file you touch; the closer doc controls local detail, and no child doc may weaken a parent.
- After a meaningful change, update the closest owning AGENTS.md (purpose, contracts, workflow, verification, child index) and remove stale text in the same change.
- Section order: Purpose, Ownership, Local Contracts, Work Guidance, Verification, Child DOX Index. Document stable contracts, not history.

## Purpose
KyDrive desktop sync: a linked Windows, macOS or Linux computer keeps chosen KyDrive workspaces in `~/KyDrive`, working offline, syncing both ways. Milestone M7 of KyDrive-server; the plan is `docs/superpowers/plans/2026-10-18-m7-desktop-sync.md` in that repo (Decisions 1-12, Part B).

## Ownership
Root owns the repo layout, CI, licence, dependency list and the app icons: `assets/kydrive-icon.svg` (the Krotri Drive mark on Heather) is the source of every Krotri icon on the three OSes, and `assets/kydrive-icon-ky.svg` (the busnes.app site icon without its page background) of the Linux Ky icon; `scripts/icons.sh` renders every icon file from them; never edit those by hand. The icon files in `macos/` and `windows/` are still the ones rendered from the earlier mark; they change with their own shells' theme (#79), not with a Linux change. Likewise the name users see comes only from ky-ui's generated brand build inputs, `assets/brand-build.json` (Krotri; macOS and Windows) and `assets/brand-build-ky.json` (Ky, the Linux default): `scripts/brand.py` writes `core/brand/brand.go`, `core/brand/brand_ky.go` (Linux without the `krotri` tag, or tag `ky`), `macos/Sources/KyDriveKit/Brand.swift`, `windows/KyDrive.Client/Brand.cs` and the name fields of `Info.plist` and `Package.appxmanifest`; the `flatpak` CI job runs `--check`. **Linux has two apps.** KyDrive (`ky`, the default and the only published one) keeps its name, look, ID, folders and channel for every installed copy. Krotri Drive (`krotri`) is a separate app beside it. `linux/packaging/apps.json` owns the ID, state folder and sync folder of each, and `core/brand/ids*.go` the core's half with the keyring service (`TestEachAppKeepsItsOwnPlaces` compares them). Never change KyDrive's values. Krotri Drive's ID is `com.krotri.drive`; it is not released yet. Neither ID ever changes: `scripts/check-channel.py`, `core/brand/ids_test.go` and `tst_autostart` hold them. CMake's `KY_BRAND=ky|krotri` and `scripts/flatpak.sh` select the app; its core takes the `krotri` tag. macOS and Windows build Krotri only, and there IDs, `~/KyDrive`, the keyring service, the Run key and the StartupTask ID stay KyDrive. Binaries and project names stay KyDrive everywhere. One Go process per user (`core/`) hosts an isolated sync engine per account; a thin native shell per OS drives it over local JSON-RPC. One repo so core and shells version together.

`CHANGELOG.md` owns pending application release notes and upgrade impact. A version bump alone does not publish a release.

## Local Contracts
- **User work is never deleted.** No path deletes a local edit that never uploaded: stale edits become conflict copies uploaded beside the server version; lost access, unchoosing a workspace, a server-side removal and a revoke with wipe move such files to `~/KyDrive/Unsynced/`.
- **Tokens, device signing keys and the TLS pin live only in the OS keyring** (service `KyDrive`, user = `account:<SHA-256 identity tuple>` with a random suffix for replacement slots; each active item holds all of them, and pending cleanup items stay reserved). Never on disk, in logs or in IPC answers.
- Account identity is `(server origin, KyIdentity issuer, sub, org_id)`; old servers use a separate local-`user_id` namespace, and identity-less legacy links have a private provisional slot. Origin-keyed items are read only for migration. Each account owns its database, root, watcher and retry memory; removal never adopts or deletes another account’s data.
- **IPC is owner-only:** a Unix socket at 0600 inside a 0700 directory (Windows: the per-user profile's ACL).
- **Strong TLS is the core default:** `core/go.mod` sets `godebug fips140=on` for
  every packaged core; runtime overrides must retain it in the supported profile.
  Shells contain no HTTPS client. docs/TLS-KEY-POLICY.md owns endpoint-key migration and profile limits.
- **No plain http in the Linux package:** the Flatpak core is built with `-tags=httpsonly`, which compiles out the loopback exception; `TestPackagedCoreIsHTTPSOnly` holds the manifest and `scripts/flatpak.sh` to it.
- **The server is the source of truth for wire shapes:** KyDrive-server `internal/api` (`drive_changes.go`, `drive_uploads.go`, `devices.go`).
- Shells contain no sync logic: they call the core and render what it reports.
- Shells keep Apply disabled while the workspace list is empty: an empty list is one that did not load, and choosing nothing evicts every workspace.
- Go dependencies are limited to `modernc.org/sqlite`, `github.com/zalando/go-keyring`, `github.com/fsnotify/fsnotify`, `golang.org/x/sys`; any addition needs an MIT/BSD/Apache-compatible licence and an entry in docs/DEPENDENCIES.md.

## Work Guidance
- YAGNI: minimal code, short meaningful comments.
- Write the failing test first and watch it fail.
- Run every Go build or test, and every CMake build, in a capped scope: `systemd-run --user --scope -q -p MemoryMax=6G -p MemorySwapMax=0 -- <cmd>`.

## Verification

- Merge gate `core (ubuntu-24.04)` requires every application CI job in `.github/workflows/ci.yml` to succeed on pull requests and merge-queue candidates.

- Scorecard (`.github/workflows/scorecard.yml`) publishes public supply-chain security results on default-branch pushes, weekly and after branch-protection changes. Keep publishing restricted to the default branch, action pins immutable, checkout credentials disabled and OIDC/code-scanning writes scoped to the analysis job. README’s live Scorecard badge needs a successful published run.
- `.github/workflows/ci.yml` runs the core tests on Ubuntu, then on Windows and macOS (`core-other`) once Ubuntu passes, builds and tests the Linux shell and builds the Flatpak once per app (releases publish only KyDrive, `KyDrive-linux.flatpak`; `scripts/check-channel.py` refuses any other ID, name, exported file or permission in it; `two-apps` then runs both bundles side by side), builds, tests and launches the macOS app after the Ubuntu core tests pass, and signs and notarizes it on `main` and tags once the secrets exist. On a `v*` tag the `release` job checks the tag against the six version fields listed in docs/RELEASING.md and publishes every package, with `SHA256SUMS`, build provenance attestations and their bundle `KyDrive-<tag>.intoto.jsonl`, to a GitHub Release. A suffixed tag is a pre-release whose notes start with `.github/release-notes/prerelease.md`; keep that file true to what the packages are (it says they are unsigned).
- CodeQL (`.github/workflows/codeql.yml`, `security-extended`) scans Actions and Go on every non-draft pull request; Swift, C# and C++ need a build on each OS runner, so they run on push to `main`, weekly and by hand. Repository default setup must stay off or its uploads are rejected.
- `windows-shell` builds and tests the Windows shell against a fake and the real core, and builds the MSIX and zip.
- Every release build of the core (Windows step, `macos/scripts/bundle.sh`, the Flatpak manifest) uses `CGO_ENABLED=0 -trimpath -ldflags=-buildid=` (the Linux one also `-tags=httpsonly`, or `krotri,httpsonly` for Krotri Drive); the `core-checks` job's `release core is repeatable` step builds all five targets from two directories and fails unless they match and embed `DefaultGODEBUG=fips140=on`. Change the flags in all four places together. `docs/VERIFYING-RELEASES.md` tells users how to check a release; `docs/ASSURANCE-CASE.md` must change with any trust boundary.
- Real-server checks are in `core/AGENTS.md`.
- CI's `real-server` job builds an immutable public KyDrive server source pin and exercises
  the complete engine suite and built-daemon smoke test, supplementing the
  three-platform fake/core and native-shell jobs. The smoke test owns a private
  D-Bus/keyring session and disposable server data; it must retain token-custody,
  watcher-upload, revoke/wipe, preserved-edit, relink, unlink, typed-Krotri-address refusal and
  file-browser assertions.
  Release publication depends on this job too.

## Child DOX Index

- `docs/AGENTS.md` — mdBook manual, `PARITY.md`, chapter ownership and documentation checks.
- `core/` — Go sync core: `kydrive-sync` daemon and `ctl`, REST client, linking, sync engine.
- `linux/` — Qt6/Kirigami tray shell, systemd user unit and Flatpak.
- `macos/` — SwiftUI menu bar shell, the core as a bundled launch agent, signing.
- `windows/` — WinUI 3 tray shell, unsigned MSIX and zip.
