import AppKit
import UserNotifications

/// What the menu shows. Holds no sync logic: every value comes from the core's answers.
@MainActor
public final class AppModel: ObservableObject {
    @Published private(set) var accounts: [DriveAccount] = []
    @Published private(set) var status = Status()
    @Published private(set) var workspaces: [Choice] = []
    @Published private(set) var conflicts: [Issue] = []
    @Published private(set) var linking = false
    @Published private(set) var actionError = "" // the last action's error, cleared by the next success
    @Published private(set) var offline: String? // set while Status fails
    @Published private(set) var startAtLogin = false

    /// A new `warn` activity, as plain text.
    public var onWarning: (String) -> Void = { _ in }
    /// Nothing answers on the socket.
    public var onNotRunning: () -> Void = {}
    var openURL: (URL) -> Void = { NSWorkspace.shared.open($0) }
    /// Start at login (the core's launch agent): its real state, and the switch. Off until the
    /// user turns it on.
    public var startsAtLogin: () -> Bool = { false }
    public var setStartsAtLogin: (Bool) throws -> Void = { _ in }
    /// This app's release. A running core older than it (left from before an upgrade) is asked to
    /// quit, at most once a minute (it refuses while it syncs), so the app's own core replaces it.
    public var version = ""
    private var quitAsked: Date?
    /// Q8: ends a core that reports no version (the released 0.6.0, which has no Quit); true if
    /// it did. Unset, such a core is left alone.
    public var endUnversionedCore: (() -> Bool)?
    private var unversionedEnded: Date?
    @Published private(set) var olderRunning = false // an unversioned core could not be ended

    var core: CoreClient
    private var lastActivity: Int64 = -1
    private var refreshing = false
    private var actions = 0
    private var timer: Timer?

    public init(core: CoreClient) { self.core = core }

    public func start() {
        Task { await refresh() }
        timer = Timer.scheduledTimer(withTimeInterval: 3, repeats: true) { [weak self] _ in
            Task { await self?.refresh() }
        }
    }

    /// KyDrive stopped accepting this computer's credential: sign in again to the same account.
    var signedOut: Bool { status.state == "signed_out" && !status.server.isEmpty }

    var shownError: String? {
        let stale = olderRunning && (status.version ?? "").isEmpty
        let e = offline ?? (actionError.isEmpty ? (stale ? "An older \(Brand.name) is still running. Log out and back in to finish the upgrade." : status.error) : actionError)
        return e.isEmpty ? nil : e
    }

    /// What a file removal waits for, shown with its own button in place of the error.
    var filesWait: String? {
        status.filesWait == true && shownError == status.error ? status.error : nil
    }

    func refresh() async {
        guard !refreshing else { return }
        refreshing = true
        defer { refreshing = false }
        startAtLogin = startsAtLogin()
        do {
            let startedWith = core.accountID
            let list: [DriveAccount]? = try? await core.call("Accounts")
            guard startedWith == core.accountID else { return }
            if let list {
                accounts = list
                let next = accounts.contains(where: { $0.id == core.accountID }) ? core.accountID : (accounts.first?.id ?? "")
                if next != core.accountID { resetAccount(next) }
            }
            let client = core
            let s: Status = try await client.call("Status")
            guard client.accountID == core.accountID else { return }
            let wasLinked = status.linked
            status = s
            offline = nil
            if let running = s.version, !running.isEmpty, !version.isEmpty, running.compare(version, options: .numeric) == .orderedAscending,
               quitAsked.map({ Date().timeIntervalSince($0) > 60 }) ?? true {
                quitAsked = Date()
                _ = try? await core.call("Quit") as Empty
            }
            // Ended while idle, once; if it could not be, or one still answers a minute later,
            // the user is told.
            if (s.version ?? "").isEmpty, let end = endUnversionedCore, !olderRunning, s.state != "syncing" {
                if let at = unversionedEnded {
                    olderRunning = Date().timeIntervalSince(at) > 60
                } else {
                    unversionedEnded = Date()
                    olderRunning = !end()
                }
            }
            let issues: [Issue] = try await client.call("Conflicts")
            let activity: [Activity] = try await client.call("Activity", ["After": max(lastActivity, 0)])
            guard client.accountID == core.accountID else { return }
            conflicts = issues
            announce(activity)
            if s.linked && !wasLinked { await loadWorkspaces() }
        } catch {
            offline = error.localizedDescription
            if error as? CoreError == .notRunning { onNotRunning() }
        }
    }

    /// The first read only sets the baseline; later warnings are announced once, oldest first.
    private func announce(_ newestFirst: [Activity]) {
        let baseline = lastActivity < 0
        for a in newestFirst.reversed() where a.id > lastActivity {
            if !baseline && a.level == "warn" { onWarning(a.message) }
            lastActivity = a.id
        }
        lastActivity = max(lastActivity, 0)
    }

    func loadWorkspaces() async {
        let selected = core.accountID
        do {
            let list: [Choice] = try await core.call("Workspaces")
            guard selected == core.accountID else { return }
            workspaces = list
            actionError = ""
        } catch {
            actionError = error.localizedDescription
        }
    }

    /// Link and SignIn return once the user approves in the browser, after the core's
    /// ten-minute timeout, or on CancelLink.
    func link(server: String, name: String, addingAccount: Bool = false) async {
        if !addingAccount { await waitForBrowser("Link", ["Server": server, "Name": name]); return }
        linking = true
        do {
            let account: DriveAccount = try await core.call("AddAccount", ["Server": server, "Name": name])
            resetAccount(account.id)
            actionError = ""
        } catch { actionError = error.localizedDescription }
        linking = false
        await refresh()
        if actionError.isEmpty { await loadWorkspaces() }
    }
    func selectAccount(_ id: String) async {
        guard !linking, !refreshing, actions == 0 else { return }
        resetAccount(id)
        await refresh()
        if status.linked { await loadWorkspaces() }
    }
    private func resetAccount(_ id: String) {
        core.accountID = id
        status = Status(); workspaces = []; conflicts = []; lastActivity = -1
    }
    func signIn() async { await waitForBrowser("SignIn", [:]) }
    func cancelLink() async { await act("CancelLink", [:]) }

    private func waitForBrowser(_ method: String, _ params: [String: Any]) async {
        linking = true
        await act(method, params)
        linking = false
        if actionError.isEmpty { await loadWorkspaces() }
    }

    func setStartAtLogin(_ on: Bool) {
        do {
            try setStartsAtLogin(on)
            actionError = ""
        } catch {
            actionError = "Could not change Start at login: " + error.localizedDescription
        }
        startAtLogin = startsAtLogin()
    }

    func unlink(removeFiles: Bool) async { await act("RemoveAccount", ["RemoveFiles": removeFiles]); await selectAccount("") }
    func pause(_ paused: Bool) async { await act("Pause", ["Paused": paused]) }
    // question is the one that was shown (heldQuestion): the core refuses to delete for an older one.
    func confirmDeletes(workspace: String, question: String, allow: Bool) async {
        await act("ConfirmDeletes", ["Workspace": workspace, "Question": question, "Allow": allow])
    }
    /// Ends the wait of a file removal for a folder that is not there: its files stay.
    func keepFiles() async { await act("KeepFiles", [:]) }
    func choose(_ ids: [String]) async {
        await act("Choose", ["IDs": ids])
        if actionError.isEmpty { await loadWorkspaces() }
    }

    private func act(_ method: String, _ params: [String: Any]) async {
        actions += 1; defer { actions -= 1 }
        do {
            let _: Empty = try await core.call(method, params)
            actionError = ""
        } catch {
            actionError = error.localizedDescription
        }
        await refresh()
    }

    /// Shows the sync root in Finder; never launches what is there.
    func openFolder() {
        if !status.root.isEmpty { NSWorkspace.shared.selectFile(nil, inFileViewerRootedAtPath: status.root) }
    }

    func openInBrowser() {
        if let url = webURL(status.server) { openURL(url) }
    }
}

/// url only if it is http or https with a host; anything else could run an app or a script.
public func webURL(_ s: String) -> URL? {
    guard let url = URL(string: s), let scheme = url.scheme?.lowercased(), scheme == "https" || scheme == "http",
          let host = url.host, !host.isEmpty else { return nil }
    return url
}

/// A notification for a core warning. Its body is plain text; nothing in it is interpreted.
public func notice(_ message: String) -> UNMutableNotificationContent {
    let content = UNMutableNotificationContent()
    content.title = Brand.name
    content.body = message
    return content
}
