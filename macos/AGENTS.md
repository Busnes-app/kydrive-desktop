## Purpose
The macOS shell: a SwiftUI `MenuBarExtra` app (`KyDrive.app`, bundle id `com.kysecurity.drive`, macOS 13+) that drives `kydrive-sync` and renders its state. A Swift package; `scripts/bundle.sh` assembles the app.

## Ownership
- `Sources/KyDriveKit/CoreClient.swift` — socket path, JSON-RPC 1.0 client (`Core.<Method>`, one JSON object per line, one connection per call), the core's reply types; the only link to the core.
- `Sources/KyDriveKit/AppModel.swift` — what the menu shows, actions, warning announcements, `webURL`, `notice`.
- `Sources/KyDriveKit/Views.swift` — the menu window: brand row, link form with Cancel, sign-in-again card when `signed_out`, Start at login, workspaces, held deletes, workspaces paused while access is checked (`AccessCheck`, with `Unuploaded`), conflicts, unlink; the shared `Banner`, `Card` and `KyButtonStyle` (primary, secondary, danger), matching the Linux shell; `ScrollingMenu`, which scrolls the menu once it is taller than the screen.
- `Sources/KyDriveKit/Appearance.swift` — a Krotri build's six theme pairs (ky-ui 0.22.0 `pairsForBrand('krotri')`, Heather by default), the saved pair and System/Light/Dark mode (`appearancePair`, `appearanceMode`; a legacy `theme` migrates once), `kyThemed()` and the Settings window's `AppearanceSettings`.
- `Sources/KyDrive/KyDriveApp.swift` — `@main`, the launch agent behind Start at login, notifications, starting the core without the agent.
- `packaging/` — `Info.plist` (`LSUIElement`) and the launch agent `com.kysecurity.drive.sync.plist`.
- `scripts/bundle.sh` — `build/KyDrive.app`: universal shell and core (`Contents/MacOS/`), agent plist (`Contents/Library/LaunchAgents/`), ad-hoc signed.

## Local Contracts
- No sync logic here: every decision comes from the core's answers. The shell never sees the token; the core keeps it in the Keychain and opens the browser to link.
- **Socket:** `$HOME/Library/Application Support/kydrive/sync.sock`, exactly the core's `filepath.Join(os.UserConfigDir(), "kydrive", "sync.sock")`. A path over 103 bytes (`sun_path`) is refused with a clear error, never truncated.
- **Plain text:** every core or server string is shown with `Text(verbatim:)`. A string literal with interpolation, `LocalizedStringKey(…)` and `AttributedString(markdown:)` parse Markdown; `PlainTextTests` refuses them in any file that imports SwiftUI. Notification bodies are plain `UNNotificationContent.body`.
- **Theme:** Heather following the system by default. Copy palette and status values from ky-ui, never approximate them; `AppearanceTests` ports ky-ui's `check-status-colours.mjs` gate (180 checks). Status colours never reuse the accent and always come with a word and an icon or dot.
- **Look:** form labels sit above their full-width controls (link form, Settings); one filled primary per group, dimmed but still filled when disabled.
- **URLs:** only `http`/`https` with a host are opened (`webURL`). The sync root is revealed with `selectFile(_:inFileViewerRootedAtPath:)`, which never launches anything.
- **Core lifecycle:** Start at login (the menu's toggle) is the bundled core as a per-user launch agent with `SMAppService.agent` (`RunAtLoad`, restarted after a crash). A fresh install starts with it off; an install that registered it earlier keeps it; the toggle shows the agent's real status. Only when the agent is not enabled and nothing answers does the app start the core itself, at most once a minute; never both, as two cores would contend for one socket: turning it on stops the core the app started first. With the agent on and nothing answering, the app asks launchd to start it (`launchctl kickstart`), at most once a minute: launchd does not restart a core that exited cleanly. A core reporting an older `Version` than the app's `CFBundleShortVersionString` is asked to `Quit`, at most once a minute, so the app's own core replaces it. A core reporting no version (the released 0.6.0, which always ran as the agent and has no `Quit`) is restarted once while not syncing with `launchctl kickstart -k`; if that fails, or one still answers a minute later, the menu says "An older KyDrive is still running. Log out and back in to finish the upgrade."

- Link submissions restore the selected retained revoked account; only the existing explicit Add account control submits `AddAccount`. Keep selectors on each request and preserve the UI shape.
- Account controls list identity/server/organization, add via browser approval, and remove only the selected account. Each client request carries its own `AccountID`; adding, selecting and fallback all call `resetAccount`, clearing linked status, workspace choices, conflicts and the notification cursor together. Successful empty lists return to the primary selector; an unavailable Accounts RPC retains the current selection.

## Work Guidance
- Builds and tests need macOS and Xcode; on Linux, push and read the `macos-shell` CI job.
- Sparkle auto-update is not done yet.
- Signing (`macos-sign` job) runs only on pushes to `main` and `v*` tags, only when `APPLE_DEVELOPER_ID_P12` is set (the Linux `signing` job checks; otherwise `macos-sign` is skipped and a release ships the unsigned zip). Repository secrets it needs:
  - `APPLE_DEVELOPER_ID_P12` — base64 of the Developer ID Application certificate and private key (`.p12`).
  - `APPLE_DEVELOPER_ID_P12_PASSWORD` — that `.p12`'s password.
  - `APPLE_TEAM_ID` — the 10-character team ID; the job checks the signature carries it.
  - `APPLE_NOTARY_KEY` — base64 of an App Store Connect API key (`AuthKey_….p8`) with Developer access, for `notarytool`.
  - `APPLE_NOTARY_KEY_ID`, `APPLE_NOTARY_ISSUER_ID` — that key's ID and issuer ID.

## Verification
- `CoreClientTests` covers linked-to-linked fallback after external removal, per-account workspace reload and lower activity IDs after add/fallback; removing the last account returns to primary Link without restart.
- `swift test` in `macos/`; set `KYDRIVE_SHOT_DIR` to save menu and Settings screenshots; set `KYDRIVE_SYNC_BIN` to a built `kydrive-sync` to also check the real core listens on the shell's path with 0700/0600 modes.
- `scripts/bundle.sh`, then open `build/KyDrive.app`.
- CI `macos-shell` runs both, checks the bundle (plists, both architectures, signature), launches the app until its core answers `ctl Status`, and uploads `KyDrive-macos-unsigned.zip`.

## Child DOX Index
None.
