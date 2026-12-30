#include "Brand.h"
#include "CoreClient.h"
#include "FakeCore.h"

#include <QDateTime>
#include <QDir>
#include <QFileInfo>
#include <QProcess>
#include <QJsonArray>
#include <QStandardPaths>
#include <QJsonDocument>
#include <QJsonObject>
#include <QLocalServer>
#include <QLocalSocket>
#include <QSignalSpy>
#include <QTemporaryDir>
#include <QTest>

#include <memory>

class TestCoreClient : public QObject
{
    Q_OBJECT
private slots:
    // KROTRI_DOMAIN reaches staging, and nothing outside krotri.app; Ky has no hosted server.
    void hostedServer()
    {
        const auto cleanup = qScopeGuard([] { qunsetenv("KROTRI_DOMAIN"); });
#if KY_KROTRI
        QCOMPARE(CoreClient::hostedServer(), QStringLiteral("https://drive.krotri.app"));
        qputenv("KROTRI_DOMAIN", "staging.krotri.app");
        QCOMPARE(CoreClient::hostedServer(), QStringLiteral("https://drive.staging.krotri.app"));
        for (const char* refused : {"example.com", "krotri.app.example.com", "evilkrotri.app", "x/krotri.app", "krotri.app:8443", "krotri.app\n", ""}) {
            qputenv("KROTRI_DOMAIN", refused);
            QCOMPARE(CoreClient::hostedServer(), QStringLiteral("https://drive.krotri.app"));
        }
#else
        qputenv("KROTRI_DOMAIN", "staging.krotri.app");
        QCOMPARE(CoreClient::hostedServer(), QString());
#endif
    }

    // The core sees a typed name as a browser would: lower case, ASCII, one kind of dot.
    void asciiAddress()
    {
        const QHash<QString, QString> cases{
            {QStringLiteral(" https://Drive.Example.com "), QStringLiteral("https://drive.example.com")},
            {QStringLiteral("drive.example.com:8443"), QStringLiteral("https://drive.example.com:8443")},
            {QStringLiteral("https://ｋrotri。app"), QStringLiteral("https://krotri.app")},
            {QStringLiteral("https://krotri%2Eapp"), QStringLiteral("https://krotri.app")},
            {QStringLiteral("krotri.app."), QStringLiteral("https://krotri.app.")}, // the core drops the dot
            {QStringLiteral("https://кrotri.app"), QStringLiteral("https://xn--rotri-txe.app")}, // another server
            {QStringLiteral("https://bücher.example"), QStringLiteral("https://xn--bcher-kva.example")},
            {QStringLiteral("http://localhost:1"), QStringLiteral("http://localhost:1")},
            {QStringLiteral("not an address"), QStringLiteral("not an address")},
            {QString(), QString()}};
        for (auto it = cases.begin(); it != cases.end(); ++it)
            QCOMPARE(CoreClient::asciiAddress(it.key()), it.value());
    }

    void addingAccountResetsNotificationCursor()
    {
        QTemporaryDir dir;
        FakeCore core(dir.filePath(QStringLiteral("sync.sock")));
        core.accounts = QJsonArray{QJsonObject{{QStringLiteral("ID"), QStringLiteral("old")}}};
        core.activityId = 100;
        core.workspaces = QJsonArray{QJsonObject{{QStringLiteral("ID"), QStringLiteral("old-workspace")}}};
        CoreClient client(dir.filePath(QStringLiteral("sync.sock")), QString());
        QSignalSpy warnings(&client, &CoreClient::warning);
        client.selectAccount(QStringLiteral("old"));
        QTRY_COMPARE(client.workspaces().size(), 1);
        client.refresh();
        QTRY_VERIFY([&] {
            for (const auto& request : core.requests)
                if (request.value(QStringLiteral("method")).toString() == QStringLiteral("Core.Activity")
                    && request.value(QStringLiteral("params")).toArray().first().toObject().value(QStringLiteral("After")).toInteger() == 100)
                    return true;
            return false;
        }());
        core.addedAccount = QJsonObject{{QStringLiteral("ID"), QStringLiteral("new")}};
        core.accounts.append(core.addedAccount);
        core.activityId = 7;
        core.workspaces = QJsonArray{QJsonObject{{QStringLiteral("ID"), QStringLiteral("new-workspace")}}};
        core.conflicts = QJsonArray{};
        client.addAccount(QStringLiteral("https://drive.example.com"), QStringLiteral("computer"));
        QTRY_COMPARE(client.accountID(), QStringLiteral("new"));
        QTRY_COMPARE(client.workspaces().size(), 1);
        QTRY_COMPARE(client.workspaces().first().toMap().value(QStringLiteral("ID")).toString(), QStringLiteral("new-workspace"));
        QTRY_VERIFY(client.conflicts().isEmpty());
        // The first read is a baseline; the next warning has a lower ID than old's cursor.
        // Responses share one ordered socket: this reply follows the initial Activity
        // response, so its callback has run before we publish the next warning.
        bool baselineRead = false;
        client.call(QStringLiteral("Status"), {}, [&](const QJsonValue&, const QString& error) { baselineRead = error.isEmpty(); });
        QTRY_VERIFY(baselineRead);
        QCOMPARE(warnings.count(), 0);
        core.activityId = 8;
        core.activityMessage = QStringLiteral("New account warning");
        client.refresh();
        QTRY_COMPARE(warnings.count(), 1);
        QCOMPARE(warnings.first().first().toString(), QStringLiteral("New account warning"));
    }

    void externalRemovalResetsFallbackAndPrimaryState()
    {
        QTemporaryDir dir;
        FakeCore core(dir.filePath(QStringLiteral("sync.sock")));
        core.accounts = QJsonArray{QJsonObject{{QStringLiteral("ID"), QStringLiteral("one")}}, QJsonObject{{QStringLiteral("ID"), QStringLiteral("two")}}};
        core.workspaces = QJsonArray{QJsonObject{{QStringLiteral("ID"), QStringLiteral("one-workspace")}}};
        CoreClient client(dir.filePath(QStringLiteral("sync.sock")), QString());
        client.selectAccount(QStringLiteral("one"));
        QTRY_COMPARE(client.workspaces().size(), 1);
        core.accounts.removeAt(0);
        core.conflicts = QJsonArray{};
        core.workspaces = QJsonArray{QJsonObject{{QStringLiteral("ID"), QStringLiteral("two-workspace")}}};
        client.refresh();
        QTRY_COMPARE(client.accountID(), QStringLiteral("two"));
        QTRY_COMPARE(client.workspaces().size(), 1);
        QTRY_COMPARE(client.workspaces().first().toMap().value(QStringLiteral("ID")).toString(), QStringLiteral("two-workspace"));
        core.accounts = QJsonArray{};
        core.status[QStringLiteral("Linked")] = false;
        client.refresh();
        QTRY_VERIFY(client.accountID().isEmpty());
        QVERIFY(client.workspaces().isEmpty());
        QVERIFY(client.conflicts().isEmpty());
    }

    // The core may give the next account linked the ID of the one before it. Nothing of the
    // first is kept, and its late answers are dropped.
    void anotherOwnerUnderTheSameID()
    {
        QTemporaryDir dir;
        FakeCore core(dir.filePath(QStringLiteral("sync.sock")));
        const auto account = [](const QString& user) {
            return QJsonArray{QJsonObject{{QStringLiteral("ID"), QStringLiteral("legacy")}, {QStringLiteral("User"), user}, {QStringLiteral("Server"), QStringLiteral("https://drive.example.com")}}};
        };
        core.accounts = account(QStringLiteral("alice"));
        CoreClient client(dir.filePath(QStringLiteral("sync.sock")), QString());
        QSignalSpy changed(&client, &CoreClient::accountChanged);
        QTRY_COMPARE(client.accountID(), QStringLiteral("legacy"));
        client.refresh();
        QTRY_VERIFY(!client.conflicts().isEmpty());
        const auto before = changed.count();
        client.refresh();
        QTest::qWait(100);
        QCOMPARE(changed.count(), before); // the same account is no change

        core.answerFiles = false;
        bool answered = false;
        client.call(QStringLiteral("Files"), {{QStringLiteral("Path"), QString()}}, [&](const QJsonValue&, const QString&) { answered = true; });
        QTRY_VERIFY(core.methods.contains(QStringLiteral("Core.Files")));
        core.accounts = account(QStringLiteral("bob"));
        core.conflicts = {};
        client.refresh();
        QTRY_COMPARE(changed.count(), before + 1);
        QVERIFY(client.conflicts().isEmpty());
        core.answerLate();
        QTest::qWait(100);
        QVERIFY(!answered);
    }

    void requestsKeepTheirAccount()
    {
        QTemporaryDir dir;
        FakeCore core(dir.filePath(QStringLiteral("sync.sock")));
        CoreClient client(dir.filePath(QStringLiteral("sync.sock")), QString());
        client.selectAccount(QStringLiteral("one"));
        client.pause(true);
        client.selectAccount(QStringLiteral("two"));
        client.pause(false);
        QTRY_VERIFY(core.methods.count(QStringLiteral("Core.Pause")) == 2);
        QStringList ids;
        for (const auto& req : core.requests)
            if (req.value(QStringLiteral("method")).toString() == QStringLiteral("Core.Pause"))
                ids << req.value(QStringLiteral("params")).toArray().first().toObject().value(QStringLiteral("AccountID")).toString();
        QCOMPARE(ids, QStringList({QStringLiteral("one"),QStringLiteral("two")}));
    }

    void answerNamesTheQuestionShown()
    {
        QTemporaryDir dir;
        FakeCore core(dir.filePath(QStringLiteral("sync.sock")));
        CoreClient client(dir.filePath(QStringLiteral("sync.sock")), QString());
        client.confirmDeletes(QStringLiteral("w1"), QStringLiteral("q1"), true);
        QTRY_COMPARE(core.methods.count(QStringLiteral("Core.ConfirmDeletes")), 1);
        for (const auto& req : core.requests)
            if (req.value(QStringLiteral("method")).toString() == QStringLiteral("Core.ConfirmDeletes")) {
                const QJsonObject sent = req.value(QStringLiteral("params")).toArray().first().toObject();
                QCOMPARE(sent.value(QStringLiteral("Question")).toString(), QStringLiteral("q1"));
                QVERIFY(sent.value(QStringLiteral("Allow")).toBool());
            }
    }

    void keepFilesIsSent()
    {
        QTemporaryDir dir;
        FakeCore core(dir.filePath(QStringLiteral("sync.sock")));
        CoreClient client(dir.filePath(QStringLiteral("sync.sock")), QString());
        client.keepFiles();
        QTRY_COMPARE(core.methods.count(QStringLiteral("Core.KeepFiles")), 1);
    }

    void refreshFillsStatusAndConflicts()
    {
        QTemporaryDir dir;
        FakeCore core(dir.filePath(QStringLiteral("sync.sock")));
        CoreClient client(dir.filePath(QStringLiteral("sync.sock")), QString());
        QSignalSpy status(&client, &CoreClient::statusChanged);
        QSignalSpy conflicts(&client, &CoreClient::conflictsChanged);
        client.refresh();
        QVERIFY(status.wait());
        QVERIFY(conflicts.count() || conflicts.wait());
        QCOMPARE(client.status().value(QStringLiteral("State")).toString(), QStringLiteral("idle"));
        QCOMPARE(client.conflicts().size(), 1);
        QVERIFY(client.connected());
    }

    void repliesMatchedById()
    {
        QTemporaryDir dir;
        FakeCore core(dir.filePath(QStringLiteral("sync.sock")));
        CoreClient client(dir.filePath(QStringLiteral("sync.sock")), QString());
        bool linked = false;
        client.call(QStringLiteral("Link"), {}, [&](const QJsonValue&, const QString& error) { linked = error.isEmpty(); });
        QSignalSpy status(&client, &CoreClient::statusChanged);
        client.refresh();
        QVERIFY(status.wait());
        QTRY_VERIFY(linked);
    }

    // The first activity read only sets the baseline; later warnings are announced once.
    void warnsOnNewActivityOnly()
    {
        QTemporaryDir dir;
        FakeCore core(dir.filePath(QStringLiteral("sync.sock")));
        CoreClient client(dir.filePath(QStringLiteral("sync.sock")), QString());
        QSignalSpy warning(&client, &CoreClient::warning);
        QSignalSpy status(&client, &CoreClient::statusChanged);
        client.refresh();
        QVERIFY(status.wait());
        QTest::qWait(100);
        QCOMPARE(warning.count(), 0);
        core.activityId = 8;
        client.refresh();
        QTRY_COMPARE(warning.count(), 1);
        QCOMPARE(warning.first().first().toString(), QStringLiteral("Lost access to Docs"));
    }

    // The window has what a notification only hints at: new ones, and those of the last day.
    void noticesKeepTheText()
    {
        QTemporaryDir dir;
        FakeCore core(dir.filePath(QStringLiteral("sync.sock")));
        const auto texts = [](const CoreClient& c) {
            QStringList out;
            for (const auto& n : c.notices())
                out << n.toMap().value(QStringLiteral("Message")).toString();
            return out;
        };
        core.activityCreated = QDateTime::currentSecsSinceEpoch() - 2 * 24 * 60 * 60;
        CoreClient client(dir.filePath(QStringLiteral("sync.sock")), QString());
        QSignalSpy status(&client, &CoreClient::statusChanged);
        client.refresh();
        QVERIFY(status.wait());
        QTest::qWait(100);
        QCOMPARE(texts(client), QStringList());
        QStringList want;
        for (int i = 8; i < 14; ++i) {
            core.activityId = i;
            core.activityMessage = QStringLiteral("Lost access to <b>%1</b>").arg(i);
            want.prepend(core.activityMessage);
            client.refresh();
            QTRY_COMPARE(texts(client).value(0), core.activityMessage);
        }
        want.removeLast();
        QCOMPARE(texts(client), want);
        client.clearNotices();
        QCOMPARE(texts(client), QStringList());

        core.activityCreated = QDateTime::currentSecsSinceEpoch() - 60;
        CoreClient restarted(dir.filePath(QStringLiteral("sync.sock")), QString());
        QSignalSpy warning(&restarted, &CoreClient::warning);
        restarted.refresh();
        QTRY_COMPARE(texts(restarted), QStringList{core.activityMessage});
        QCOMPARE(warning.count(), 0);
        restarted.selectAccount(QStringLiteral("two"));
        QCOMPARE(texts(restarted), QStringList());
    }

    // The account goes, but the server still lists this device: that stays to be read, also when
    // another account takes its place. A refused unlink is an ordinary error.
    void unlinkSaysWhatRemains()
    {
        for (const bool another : {false, true}) {
            QTemporaryDir dir;
            FakeCore core(dir.filePath(QStringLiteral("sync.sock")));
            core.accounts = QJsonArray{QJsonObject{{QStringLiteral("ID"), QStringLiteral("one")}}};
            if (another)
                core.accounts.append(QJsonObject{{QStringLiteral("ID"), QStringLiteral("two")}});
            core.workspaces = QJsonArray{QJsonObject{{QStringLiteral("ID"), QStringLiteral("w")}}};
            CoreClient client(dir.filePath(QStringLiteral("sync.sock")), QString());
            client.selectAccount(QStringLiteral("one"));
            QTRY_COMPARE(client.workspaces().size(), 1);

            const auto answered = [&core] { return core.methods.count(QStringLiteral("Core.RemoveAccount")); };
            core.errors[QStringLiteral("Core.RemoveAccount")] = QStringLiteral("busy");
            client.unlink(false);
            QTRY_COMPARE(client.error(), QStringLiteral("busy"));
            QTest::qWait(100);
            QCOMPARE(client.accountID(), QStringLiteral("one"));
            QCOMPARE(answered(), 1);

            const QString said = QStringLiteral("unlinked, but the server could not be told");
            core.errors[QStringLiteral("Core.RemoveAccount")] = said;
            core.accounts.removeFirst();
            client.unlink(false);
            const QString next = another ? QStringLiteral("two") : QString();
            QTRY_COMPARE(client.accountID(), next);
            QTRY_COMPARE(client.error(), said);
            client.loadWorkspaces();
            client.refresh();
            QTest::qWait(200);
            QCOMPARE(client.error(), said);
            client.clearError();
            QCOMPARE(client.error(), QString());
        }
    }

    // The core falls back to its config dir, never a shared temp dir (core/cmd/kydrive-sync/main.go).
    void socketPathMatchesCore()
    {
        const QByteArray saved = qgetenv("XDG_RUNTIME_DIR");
        qputenv("XDG_RUNTIME_DIR", "/run/user/4242");
        QCOMPARE(CoreClient::defaultSocketPath(), QStringLiteral("/run/user/4242/" KY_STATE "/sync.sock"));
        qunsetenv("XDG_RUNTIME_DIR");
        const QString path = CoreClient::defaultSocketPath();
        qputenv("XDG_RUNTIME_DIR", saved);
        QVERIFY2(!path.startsWith(QDir::tempPath()), qPrintable(path));
        QCOMPARE(path, QStandardPaths::writableLocation(QStandardPaths::GenericConfigLocation) + QStringLiteral("/" KY_STATE "/sync.sock"));
    }

    // Notification bodies take markup, so core text reaches them escaped.
    void warningIsEscaped()
    {
        QTemporaryDir dir;
        FakeCore core(dir.filePath(QStringLiteral("sync.sock")));
        core.activityMessage = QStringLiteral("Lost access to <img src=\"http://x/\">");
        CoreClient client(dir.filePath(QStringLiteral("sync.sock")), QString());
        QSignalSpy warning(&client, &CoreClient::warning);
        QSignalSpy status(&client, &CoreClient::statusChanged);
        client.refresh();
        QVERIFY(status.wait());
        QTest::qWait(100);
        core.activityId = 8;
        client.refresh();
        QTRY_COMPARE(warning.count(), 1);
        QCOMPARE(warning.first().first().toString(), QStringLiteral("Lost access to &lt;img src=&quot;http://x/&quot;&gt;"));
    }

    // Q5: a core older than this shell is asked to quit; a newer or unversioned one is not.
    void olderCoreIsAskedToQuit()
    {
        for (const auto& [version, quits] : {std::pair{QStringLiteral("0.0.1"), true}, {QStringLiteral("999.0.0"), false}, {QString(), false}}) {
            QTemporaryDir dir;
            FakeCore core(dir.filePath(QStringLiteral("sync.sock")));
            if (!version.isEmpty())
                core.status[QStringLiteral("Version")] = version;
            CoreClient client(dir.filePath(QStringLiteral("sync.sock")), QStringLiteral("/nonexistent/kydrive-sync"));
            QSignalSpy status(&client, &CoreClient::statusChanged);
            client.refresh();
            QVERIFY(status.wait());
            QTest::qWait(100);
            client.refresh(); // asked once a minute, not on every refresh
            QVERIFY(status.wait());
            QTest::qWait(100);
            QCOMPARE(core.methods.count(QStringLiteral("Core.Quit")), quits ? 1 : 0);
        }
    }

    // Q8: an idle unversioned (0.6.0) core that is not this user's kydrive-sync (here, the test
    // itself) is never signalled; the user is told to log out. A syncing one is left alone.
    void unversionedCoreThatCannotEndLeavesNotice()
    {
        for (const bool syncing : {false, true}) {
            QTemporaryDir dir;
            FakeCore core(dir.filePath(QStringLiteral("sync.sock")));
            if (syncing)
                core.status[QStringLiteral("State")] = QStringLiteral("syncing");
            CoreClient client(dir.filePath(QStringLiteral("sync.sock")), QStringLiteral("/nonexistent/kydrive-sync"));
            QSignalSpy status(&client, &CoreClient::statusChanged);
            client.refresh();
            QVERIFY(status.wait());
            QCOMPARE(client.error().startsWith(QStringLiteral("An older " KY_BRAND_NAME " is still running")), !syncing);
            core.status[QStringLiteral("Version")] = QStringLiteral("999.0.0");
            client.refresh();
            QVERIFY(status.wait());
            QCOMPARE(client.error(), QString());
        }
    }

    // Q8 against the released core: KYDRIVE_OLD_SYNC_BIN, a kydrive-sync built from v0.6.0, is
    // ended by the shell while idle.
    void releasedUnversionedCoreIsEnded()
    {
        const QString bin = qEnvironmentVariable("KYDRIVE_OLD_SYNC_BIN");
        if (bin.isEmpty())
            QSKIP("KYDRIVE_OLD_SYNC_BIN not set");
        QTemporaryDir home;
        QProcessEnvironment env = QProcessEnvironment::systemEnvironment();
        env.insert(QStringLiteral("HOME"), home.path());
        env.insert(QStringLiteral("XDG_RUNTIME_DIR"), home.path());
        env.insert(QStringLiteral("XDG_CONFIG_HOME"), home.filePath(QStringLiteral("config")));
        QProcess old;
        old.setProcessEnvironment(env);
        old.start(bin, {});
        const QString sock = home.filePath(QStringLiteral("kydrive/sync.sock"));
        QTRY_VERIFY_WITH_TIMEOUT(QFileInfo::exists(sock), 10000);
        CoreClient client(sock, QStringLiteral("/nonexistent/kydrive-sync"));
        client.refresh();
#if KY_KROTRI
        // It is KyDrive's, which has nothing to do with this app.
        QTRY_VERIFY(client.error().startsWith(QStringLiteral("An older " KY_BRAND_NAME)));
        QVERIFY(!old.waitForFinished(500));
        old.terminate();
        QVERIFY(old.waitForFinished());
#else
        QTRY_COMPARE_WITH_TIMEOUT(old.state(), QProcess::NotRunning, 10000);
        QCOMPARE(old.exitStatus(), QProcess::NormalExit);
        QCOMPARE(client.error().startsWith(QStringLiteral("An older " KY_BRAND_NAME)), false);
#endif
    }

    // A shell upgraded alone starts the same older core again: it is not asked to quit again.
    void sameOlderCoreIsKept()
    {
        QTemporaryDir dir;
        const QString path = dir.filePath(QStringLiteral("sync.sock"));
        auto core = std::make_unique<FakeCore>(path);
        core->status[QStringLiteral("Version")] = QStringLiteral("0.0.1");
        CoreClient client(path, QStringLiteral("/nonexistent/kydrive-sync"));
        client.setQuitCooldownMs(50);
        QSignalSpy status(&client, &CoreClient::statusChanged);
        client.refresh();
        QTRY_COMPARE(core->methods.count(QStringLiteral("Core.Quit")), 1);
        QTest::qWait(100);
        core.reset(); // it quit
        core = std::make_unique<FakeCore>(path); // the core at corePath, still 0.0.1
        core->status[QStringLiteral("Version")] = QStringLiteral("0.0.1");
        client.refresh();
        QTRY_VERIFY(status.count() >= 2);
        QTest::qWait(100); // past the quit cooldown
        client.refresh();
        QVERIFY(status.wait());
        QTest::qWait(100);
        QCOMPARE(core->methods.count(QStringLiteral("Core.Quit")), 0);
    }

    void missingCoreReportsError()
    {
        QTemporaryDir dir;
        CoreClient client(dir.filePath(QStringLiteral("none.sock")), QString());
        QString err;
        client.call(QStringLiteral("Status"), {}, [&](const QJsonValue&, const QString& e) { err = e; });
        QTRY_VERIFY(!err.isEmpty());
        QVERIFY(!client.connected());
    }

    // A connection error clears once the core answers again.
    void reconnectClearsConnectionError()
    {
        QTemporaryDir dir;
        const QString path = dir.filePath(QStringLiteral("sync.sock"));
        CoreClient client(path, QString());
        client.refresh();
        QTRY_VERIFY(!client.error().isEmpty());
        FakeCore core(path);
        QSignalSpy status(&client, &CoreClient::statusChanged);
        client.refresh();
        QVERIFY(status.wait());
        QCOMPARE(client.error(), QString());
    }
};

QTEST_GUILESS_MAIN(TestCoreClient)
#include "tst_coreclient.moc"
