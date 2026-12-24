import XCTest
@testable import KyDriveKit

@MainActor
final class CoreClientTests: XCTestCase {
    private var fake: FakeCore!
    private var model: AppModel!

    override func setUp() async throws {
        fake = try FakeCore()
        model = AppModel(core: CoreClient(socketPath: fake.path))
    }

    override func tearDown() async throws { fake.stop() }

    // core/cmd/kydrive-sync/main.go: filepath.Join(os.UserConfigDir(), "kydrive", "sync.sock").
    func testSocketPathMatchesCore() throws {
        XCTAssertEqual(try SocketPath.default(environment: ["HOME": "/Users/alice"]),
                       "/Users/alice/Library/Application Support/kydrive/sync.sock")
        XCTAssertEqual(try SocketPath.default(environment: ["HOME": "/Users/alice/"]),
                       "/Users/alice/Library/Application Support/kydrive/sync.sock")
        // XDG_RUNTIME_DIR is the core's choice only on Linux.
        XCTAssertEqual(try SocketPath.default(environment: ["HOME": "/Users/alice", "XDG_RUNTIME_DIR": "/run/user/501"]),
                       "/Users/alice/Library/Application Support/kydrive/sync.sock")
        XCTAssertThrowsError(try SocketPath.default(environment: [:]))
    }

    // The real core, given the same HOME, listens exactly where the shell looks.
    func testRealCoreListensOnTheShellsPath() async throws {
        guard let bin = ProcessInfo.processInfo.environment["KYDRIVE_SYNC_BIN"] else {
            throw XCTSkip("set KYDRIVE_SYNC_BIN to a built kydrive-sync")
        }
        let home = tempDir("kdhome")
        let path = try SocketPath.default(environment: ["HOME": home])
        let process = Process()
        process.executableURL = URL(fileURLWithPath: bin)
        process.environment = ["HOME": home, "PATH": "/usr/bin:/bin"]
        try process.run()
        defer { process.terminate(); process.waitUntilExit() }

        let core = CoreClient(socketPath: path)
        var status: Status?
        for _ in 0..<100 where status == nil {
            status = try? await core.call("Status")
            if status == nil { try await Task.sleep(nanoseconds: 100_000_000) }
        }
        let s = try XCTUnwrap(status, "no core answered on \(path)")
        XCTAssertFalse(s.linked)
        XCTAssertEqual(s.state, "unlinked")
        XCTAssertEqual(s.root, home + "/KyDrive")
        let dir = try FileManager.default.attributesOfItem(atPath: (path as NSString).deletingLastPathComponent)
        XCTAssertEqual(dir[.posixPermissions] as? Int, 0o700)
        XCTAssertEqual(try FileManager.default.attributesOfItem(atPath: path)[.posixPermissions] as? Int, 0o600)
    }

    func testOverlongSocketPathIsRefusedClearly() async {
        let path = "/Users/" + String(repeating: "a", count: 100) + "/sync.sock"
        do {
            let _: Status = try await CoreClient(socketPath: path).call("Status")
            XCTFail("an over-long path was accepted")
        } catch {
            XCTAssertEqual(error as? CoreError, .pathTooLong(path))
            XCTAssertTrue(error.localizedDescription.contains("over the 103 macOS allows"), error.localizedDescription)
        }
        XCTAssertNoThrow(try unixAddress("/" + String(repeating: "a", count: 102)))
        XCTAssertThrowsError(try unixAddress("/" + String(repeating: "a", count: 103)))
    }

    func testRequestsKeepTheirAccount() async throws {
        var one = CoreClient(socketPath: fake.path)
        one.accountID = "one"
        var two = one
        two.accountID = "two"
        let _: Empty = try await one.call("Pause", ["Paused": true])
        let _: Empty = try await two.call("Pause", ["Paused": false])
        XCTAssertEqual(fake.params("Core.Pause").compactMap { $0["AccountID"] as? String }, ["one", "two"])
    }

    func testRefreshFillsStatusAndConflicts() async {
        fake.answer("Core.Conflicts", [["ID": 1, "Workspace": "w", "Path": "a (conflict).txt", "Kind": "conflict", "Detail": "kept both", "Created": 0]])
        await model.refresh()
        XCTAssertNil(model.shownError)
        XCTAssertTrue(model.status.linked)
        XCTAssertEqual(model.status.state, "idle")
        XCTAssertEqual(model.conflicts.map(\.path), ["a (conflict).txt"])
        XCTAssertEqual(fake.methods.prefix(4), ["Core.Accounts", "Core.Status", "Core.Conflicts", "Core.Activity"])
    }

    func testActionsSendTheCoresParams() async {
        await model.choose(["a", "b"])
        await model.pause(true)
        await model.confirmDeletes(workspace: "w", question: "q1", allow: true)
        await model.unlink(removeFiles: true)
        XCTAssertEqual(fake.params("Core.Choose").first?["IDs"] as? [String], ["a", "b"])
        XCTAssertEqual(fake.params("Core.Pause").first?["Paused"] as? Bool, true)
        XCTAssertEqual(fake.params("Core.ConfirmDeletes").first?["Workspace"] as? String, "w")
        XCTAssertEqual(fake.params("Core.ConfirmDeletes").first?["Question"] as? String, "q1")
        XCTAssertEqual(fake.params("Core.ConfirmDeletes").first?["Allow"] as? Bool, true)
        XCTAssertEqual(fake.params("Core.RemoveAccount").first?["RemoveFiles"] as? Bool, true)
    }

    func testFilesWaitUntilTheyAreKept() async {
        await model.refresh()
        XCTAssertNil(model.filesWait) // an older core does not say
        var status = FakeCore.status
        status["Linked"] = false
        status["Error"] = "the folder is not there"
        status["FilesWait"] = true
        fake.answer("Core.Status", status)
        await model.keepFiles()
        XCTAssertEqual(fake.methods.filter { $0 == "Core.KeepFiles" }.count, 1)
        XCTAssertEqual(model.filesWait, "the folder is not there")
        fake.fail("Core.KeepFiles", "refused")
        await model.keepFiles()
        XCTAssertNil(model.filesWait)
        XCTAssertEqual(model.shownError, "refused")
    }

    // A failed action's error stays up through the refresh that follows it.
    func testCoreErrorIsShown() async {
        await model.refresh()
        fake.fail("Core.Choose", "workspace not found")
        await model.choose(["x"])
        XCTAssertEqual(model.shownError, "workspace not found")
    }

    // Link waits for the browser for up to ten minutes; Status must keep answering meanwhile.
    func testPendingLinkDoesNotBlockStatus() async {
        fake.holdLink = true
        let link = Task { await model.link(server: "https://drive.example.com", name: "mac") }
        for _ in 0..<500 where !fake.methods.contains("Core.Link") { try? await Task.sleep(nanoseconds: 10_000_000) }
        XCTAssertTrue(model.linking)
        let before = fake.params("Core.Status").count
        await model.refresh()
        XCTAssertGreaterThan(fake.params("Core.Status").count, before)
        fake.releaseLink()
        await link.value
        XCTAssertFalse(model.linking)
        XCTAssertEqual(fake.params("Core.Link").first?["Server"] as? String, "https://drive.example.com")
    }

    // A pending link or sign-in can be cancelled; signing in again calls the core's SignIn.
    func testCancelLinkAndSignIn() async {
        fake.holdLink = true
        let link = Task { await model.link(server: "https://drive.example.com", name: "mac") }
        for _ in 0..<500 where !fake.methods.contains("Core.Link") { try? await Task.sleep(nanoseconds: 10_000_000) }
        await model.cancelLink()
        XCTAssertTrue(fake.methods.contains("Core.CancelLink"))
        fake.releaseLink()
        await link.value
        await model.signIn()
        XCTAssertTrue(fake.methods.contains("Core.SignIn"))
        XCTAssertFalse(model.linking)
    }

    // Start at login shows the real state, and a refused change says so.
    // Q5: a core older than the app is asked to quit, once a minute; a newer or unversioned one is not.
    func testOlderCoreIsAskedToQuit() async {
        model.version = "0.6.0"
        for (version, quits) in [("0.5.9", 1), ("0.10.0", 0), ("", 0)] {
            fake.stop()
            fake = try! FakeCore()
            var status = FakeCore.status
            status["Version"] = version
            fake.answer("Core.Status", status)
            model = AppModel(core: CoreClient(socketPath: fake.path))
            model.version = "0.6.0"
            await model.refresh()
            await model.refresh()
            XCTAssertEqual(fake.methods.filter { $0 == "Core.Quit" }.count, quits, "core \(version)")
        }
    }

    // Q8: an idle core with no version (the released 0.6.0) is ended once; if it cannot be,
    // the user is told. A syncing one is left alone.
    func testUnversionedCoreIsEnded() async {
        var ends = 0
        model.endUnversionedCore = { ends += 1; return false }
        var status = FakeCore.status
        status["State"] = "syncing"
        fake.answer("Core.Status", status)
        await model.refresh()
        XCTAssertEqual(ends, 0)
        status["State"] = "idle"
        fake.answer("Core.Status", status)
        await model.refresh()
        await model.refresh()
        XCTAssertEqual(ends, 1)
        XCTAssertEqual(model.shownError, "An older Krotri Drive is still running. Log out and back in to finish the upgrade.")
        status["Version"] = "9.9.9"
        fake.answer("Core.Status", status)
        await model.refresh()
        XCTAssertNil(model.shownError)
    }

    func testStartAtLogin() async {
        var on = false
        model.startsAtLogin = { on }
        model.setStartsAtLogin = { on = $0 }
        await model.refresh()
        XCTAssertFalse(model.startAtLogin)
        model.setStartAtLogin(true)
        XCTAssertTrue(model.startAtLogin)
        model.setStartsAtLogin = { _ in throw CoreError.message("refused") }
        model.setStartAtLogin(false)
        XCTAssertTrue(model.startAtLogin)
        XCTAssertEqual(model.shownError, "Could not change Start at login: refused")
    }

    // The first activity read only sets the baseline; later warnings are announced once.
    func testAddingAccountResetsWorkspaceAndNotificationState() async {
        let one: [String: Any] = ["ID": "one", "Server": "https://drive.example.com", "User": "person", "OrgID": "one"]
        let two: [String: Any] = ["ID": "two", "Server": "https://drive.example.com", "User": "person", "OrgID": "two"]
        fake.answer("Core.Accounts", [one])
        fake.answer("Core.Workspaces", [["ID": "one-workspace", "Name": "One", "Kind": "group", "Role": "editor", "Chosen": true]])
        fake.answer("Core.Activity", [["ID": 100, "Created": 0, "Level": "warn", "Message": "Old warning"]])
        await model.selectAccount("one")
        var warnings: [String] = []
        model.onWarning = { warnings.append($0) }
        fake.answer("Core.Accounts", [one, two])
        fake.answer("Core.AddAccount", two)
        fake.answer("Core.Workspaces", [["ID": "two-workspace", "Name": "Two", "Kind": "group", "Role": "editor", "Chosen": true]])
        fake.answer("Core.Activity", [["ID": 7, "Created": 0, "Level": "warn", "Message": "Baseline"]])
        await model.link(server: "https://drive.example.com", name: "computer", addingAccount: true)
        XCTAssertEqual(model.core.accountID, "two")
        XCTAssertEqual(model.workspaces.map(\.id), ["two-workspace"])
        XCTAssertTrue(warnings.isEmpty)
        fake.answer("Core.Activity", [["ID": 8, "Created": 0, "Level": "warn", "Message": "New account warning"]])
        await model.refresh()
        XCTAssertEqual(warnings, ["New account warning"])
    }

    func testRevokedLinkRestoresSelectedPrimaryAndAddedAccounts() async {
        for id in ["legacy", "one"] {
            fake.answer("Core.Accounts", [["ID": id, "Server": "https://drive.example.com", "User": "person", "OrgID": "one"]])
            var status = FakeCore.status
            status["Linked"] = false; status["State"] = "revoked"
            fake.answer("Core.Status", status)
            await model.selectAccount(id)
            let before = fake.params("Core.AddAccount").count
            await model.link(server: "https://drive.example.com", name: "computer")
            XCTAssertEqual(fake.params("Core.AddAccount").count, before)
            XCTAssertEqual(fake.params("Core.Link").last?["AccountID"] as? String, id)
            XCTAssertEqual(model.core.accountID, id)
            fake.answer("Core.Accounts", [["ID": id, "Server": "https://drive.example.com", "User": "person", "OrgID": "one"], ["ID": "new", "Server": "https://drive.example.com", "User": "other", "OrgID": "two"]])
            fake.answer("Core.AddAccount", ["ID": "new", "Server": "https://drive.example.com", "User": "other", "OrgID": "two"])
            await model.link(server: "https://drive.example.com", name: "computer", addingAccount: true)
            XCTAssertEqual(fake.params("Core.AddAccount").count, before + 1)
            XCTAssertEqual(model.core.accountID, "new")
        }
    }

    func testAccountsReadFailureKeepsTheCurrentSelection() async {
        fake.answer("Core.Accounts", [["ID": "one", "Server": "https://drive.example.com", "User": "person", "OrgID": "one"]])
        fake.answer("Core.Workspaces", [["ID": "one-workspace", "Name": "One", "Kind": "group", "Role": "editor", "Chosen": true]])
        await model.selectAccount("one")
        fake.fail("Core.Accounts", "temporarily unavailable")
        await model.refresh()
        XCTAssertEqual(model.core.accountID, "one")
        XCTAssertEqual(model.accounts.map(\.id), ["one"])
        XCTAssertEqual(model.workspaces.map(\.id), ["one-workspace"])
    }

    func testExternalRemovalLoadsFallbackWorkspacesAndResetsNotifications() async {
        let one: [String: Any] = ["ID": "one", "Server": "https://drive.example.com", "User": "person", "OrgID": "one"]
        let two: [String: Any] = ["ID": "two", "Server": "https://drive.example.com", "User": "person", "OrgID": "two"]
        fake.answer("Core.Accounts", [one, two])
        fake.answer("Core.Workspaces", [["ID": "one-workspace", "Name": "One", "Kind": "group", "Role": "editor", "Chosen": true]])
        fake.answer("Core.Activity", [["ID": 100, "Created": 0, "Level": "warn", "Message": "Old account warning"]])
        var warnings: [String] = []
        model.onWarning = { warnings.append($0) }
        await model.selectAccount("one")
        XCTAssertEqual(model.workspaces.map(\.id), ["one-workspace"])
        fake.answer("Core.Accounts", [two]) // removal by ctl/another shell
        fake.answer("Core.Workspaces", [["ID": "two-workspace", "Name": "Two", "Kind": "group", "Role": "editor", "Chosen": true]])
        fake.answer("Core.Activity", [["ID": 7, "Created": 0, "Level": "warn", "Message": "Baseline"]])
        await model.refresh()
        XCTAssertEqual(model.core.accountID, "two")
        XCTAssertEqual(model.workspaces.map(\.id), ["two-workspace"])
        XCTAssertEqual(fake.params("Core.Workspaces").last?["AccountID"] as? String, "two")
        XCTAssertTrue(warnings.isEmpty)
        fake.answer("Core.Activity", [["ID": 8, "Created": 0, "Level": "warn", "Message": "Two's new warning"]])
        await model.refresh()
        XCTAssertEqual(warnings, ["Two's new warning"])
        fake.answer("Core.Accounts", [Any]())
        var status = FakeCore.status
        status["Linked"] = false
        fake.answer("Core.Status", status)
        await model.refresh()
        XCTAssertEqual(model.core.accountID, "")
        XCTAssertTrue(model.workspaces.isEmpty)
        await model.link(server: "https://drive.example.com", name: "computer")
        XCTAssertEqual(fake.params("Core.Link").last?["AccountID"] as? String, "")
    }

    func testWarnsOnNewActivityOnly() async {
        var warnings: [String] = []
        model.onWarning = { warnings.append($0) }
        fake.answer("Core.Activity", [["ID": 7, "Created": 0, "Level": "warn", "Message": "old"]])
        await model.refresh()
        XCTAssertEqual(warnings, [])
        fake.answer("Core.Activity", [["ID": 9, "Created": 0, "Level": "warn", "Message": "Lost access to Docs"],
                                      ["ID": 8, "Created": 0, "Level": "info", "Message": "synced"]])
        await model.refresh()
        await model.refresh()
        XCTAssertEqual(warnings, ["Lost access to Docs"])
        XCTAssertEqual(fake.params("Core.Activity").last?["After"] as? Int, 9)
    }

    func testMissingCoreReportsNotRunning() async {
        let lonely = AppModel(core: CoreClient(socketPath: tempDir("kdnone") + "/sync.sock"))
        var asked = 0
        lonely.onNotRunning = { asked += 1 }
        await lonely.refresh()
        XCTAssertEqual(lonely.shownError, "Krotri Drive sync is not running")
        XCTAssertEqual(asked, 1)
    }

    func testOnlyWebURLsOpen() async {
        XCTAssertNotNil(webURL("https://drive.example.com"))
        XCTAssertNotNil(webURL("HTTP://127.0.0.1:8080"))
        for bad in ["javascript:alert(1)", "file:///Applications/Calculator.app", "x-apple.systempreferences:",
                    "vnc://drive.example.com", "https:///nohost", "", "drive.example.com"] {
            XCTAssertNil(webURL(bad), bad)
        }
        var opened: [URL] = []
        model.openURL = { opened.append($0) }
        var status = FakeCore.status
        status["Server"] = "file:///Applications/Calculator.app"
        fake.answer("Core.Status", status)
        await model.refresh()
        model.openInBrowser()
        XCTAssertEqual(opened, [])
        fake.answer("Core.Status", FakeCore.status)
        await model.refresh()
        model.openInBrowser()
        XCTAssertEqual(opened, [URL(string: "https://drive.example.com")!])
    }
}
