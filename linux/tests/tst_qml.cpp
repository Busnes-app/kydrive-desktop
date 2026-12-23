#include "Appearance.h"
#include "Autostart.h"
#include "Brand.h"
#include "CoreClient.h"
#include "FakeCore.h"

#include <KLocalizedQmlContext>
#include <KLocalizedString>

#include <QIcon>
#include <QNetworkAccessManager>
#include <QQmlNetworkAccessManagerFactory>
#include <QQuickItem>

#include <QQmlApplicationEngine>
#include <QQmlContext>
#include <QQuickWindow>
#include <QSettings>
#include <QSignalSpy>
#include <QTemporaryDir>
#include <QTest>

// Records every network request QML makes; markup from the server must never cause one.
class RecordingNam : public QNetworkAccessManager
{
public:
    explicit RecordingNam(QStringList* log, QObject* parent) : QNetworkAccessManager(parent), m_log(log) {}

protected:
    QNetworkReply* createRequest(Operation op, const QNetworkRequest& req, QIODevice* data) override
    {
        *m_log << req.url().toString();
        return QNetworkAccessManager::createRequest(op, req, data);
    }

private:
    QStringList* m_log;
};

class RecordingFactory : public QQmlNetworkAccessManagerFactory
{
public:
    QStringList requests;
    QNetworkAccessManager* create(QObject* parent) override { return new RecordingNam(&requests, parent); }
};

// Loads the real Main.qml against a fake core and fails on any QML warning. With
// KYDRIVE_SHOT_DIR set it also saves each state as a 1440x900 PNG.
class TestQml : public QObject
{
    Q_OBJECT
private:
    QTemporaryDir m_settingsDir;
    QSettings m_settings{m_settingsDir.filePath(QStringLiteral("kydrive.ini")), QSettings::IniFormat};
    Appearance m_appearance{&m_settings};
    Autostart m_autostart{m_settingsDir.filePath(QStringLiteral("autostart/com.kysecurity.drive.desktop")), QStringLiteral("kydrive-desktop"), false};
    QStringList m_warnings;

    void save(QQuickWindow* window, const QString& shot)
    {
        if (const QString dir = qEnvironmentVariable("KYDRIVE_SHOT_DIR"); !dir.isEmpty())
            window->grabWindow().save(dir + QLatin1Char('/') + shot + QStringLiteral(".png"));
    }

    // render shows the window for the fake core's state and returns its top item.
    QQuickItem* render(QQmlApplicationEngine& engine, CoreClient& client, const QString& shot)
    {
        m_warnings.clear();
        connect(&engine, &QQmlEngine::warnings, this, [this](const QList<QQmlError>& list) {
            for (const QQmlError& e : list)
                m_warnings << e.toString();
        });
        loadBundledFonts();
        QIcon::setThemeName(QStringLiteral("breeze")); // so message icons show, as on a desktop
        KLocalization::setupLocalizedContext(&engine);
        engine.rootContext()->setContextProperty(QStringLiteral("Core"), &client);
        engine.rootContext()->setContextProperty(QStringLiteral("brandName"), QStringLiteral(KY_BRAND_NAME));
        engine.rootContext()->setContextProperty(QStringLiteral("Appearance"), &m_appearance);
        engine.rootContext()->setContextProperty(QStringLiteral("Autostart"), &m_autostart);
        engine.load(QUrl(QStringLiteral("qrc:/qml/Main.qml")));
        if (engine.rootObjects().size() != 1)
            return nullptr;
        auto* window = qobject_cast<QQuickWindow*>(engine.rootObjects().constFirst());
        QSignalSpy status(&client, &CoreClient::statusChanged);
        client.refresh();
        if (!status.wait())
            return nullptr;
        if (!qEnvironmentVariable("KYDRIVE_SHOT_DIR").isEmpty())
            window->resize(1440, 900);
        window->show();
        if (!QTest::qWaitForWindowExposed(window))
            return nullptr;
        QTest::qWait(500);
        if (!m_warnings.isEmpty())
            qWarning() << m_warnings;
        save(window, shot);
        return m_warnings.isEmpty() ? window->contentItem() : nullptr;
    }

    void show(FakeCore&, const QString& socket, const QString& shot)
    {
        CoreClient client(socket, QString());
        QQmlApplicationEngine engine;
        QVERIFY(render(engine, client, shot));
    }

private slots:
    void initTestCase() { KLocalizedString::setApplicationDomain("kydrive-desktop"); }

    void revokedLinkRouting_data()
    {
        QTest::addColumn<QString>("id");
        QTest::addColumn<bool>("adding");
        for (const auto& id : {QStringLiteral("legacy"), QStringLiteral("one")}) {
            QTest::newRow(qPrintable(id + QStringLiteral(" restore"))) << id << false;
            QTest::newRow(qPrintable(id + QStringLiteral(" add"))) << id << true;
        }
    }

    void revokedLinkRouting()
    {
        QFETCH(QString, id);
        QFETCH(bool, adding);
        QTemporaryDir dir;
        FakeCore core(dir.filePath(QStringLiteral("s")));
        core.accounts = {QJsonObject{{QStringLiteral("ID"), id}}, QJsonObject{{QStringLiteral("ID"), QStringLiteral("new")}}};
        core.addedAccount = {{QStringLiteral("ID"), QStringLiteral("new")}};
        core.status = {{QStringLiteral("Linked"), false}, {QStringLiteral("State"), QStringLiteral("revoked")},
                       {QStringLiteral("Server"), QStringLiteral("https://drive.example.com")}};
        CoreClient client(dir.filePath(QStringLiteral("s")), QString());
        QQmlApplicationEngine engine;
        auto* item = render(engine, client, QStringLiteral("revoked-routing"));
        QVERIFY(item);
        QTRY_COMPARE(client.accountID(), id);
        QTRY_COMPARE(client.status().value(QStringLiteral("State")).toString(), QStringLiteral("revoked"));
        engine.rootObjects().first()->setProperty("addingAccount", adding);
        QQuickItem* button = nullptr;
        QList<QQuickItem*> todo{item};
        while (!todo.isEmpty()) {
            auto* current = todo.takeFirst();
            todo << current->childItems();
            if (current->property("placeholderText").toString() == QStringLiteral("https://drive.example.com"))
                current->setProperty("text", QStringLiteral("https://drive.example.com"));
            if (current->property("text").toString() == QStringLiteral("Link") && current->metaObject()->indexOfSignal("clicked()") >= 0)
                button = current;
        }
        QVERIFY(button);
        QTRY_VERIFY(button->property("enabled").toBool());
        QVERIFY(QMetaObject::invokeMethod(button, "clicked"));
        const auto expected = adding ? QStringLiteral("Core.AddAccount") : QStringLiteral("Core.Link");
        QTRY_VERIFY(core.methods.contains(expected));
        client.refresh(); // release FakeCore's held Link on its next Status response
        QTRY_VERIFY(!client.linking());
        QVERIFY(!core.methods.contains(adding ? QStringLiteral("Core.Link") : QStringLiteral("Core.AddAccount")));
        QCOMPARE(client.accountID(), adding ? QStringLiteral("new") : id);
        QVERIFY2(m_warnings.isEmpty(), qPrintable(m_warnings.join(QLatin1Char('\n'))));
    }

    void failedAddKeepsIntentUntilCancelOrSuccess()
    {
        QTemporaryDir dir;
        FakeCore core(dir.filePath(QStringLiteral("s")));
        core.accounts = {QJsonObject{{QStringLiteral("ID"), QStringLiteral("one")}}};
        fillLinked(core);
        core.workspaces = {QJsonObject{{QStringLiteral("ID"), QStringLiteral("a")}, {QStringLiteral("Name"), QStringLiteral("A")}, {QStringLiteral("Chosen"), true}}};
        CoreClient client(dir.filePath(QStringLiteral("s")), QString());
        QQmlApplicationEngine engine;
        auto* item = render(engine, client, QStringLiteral("add-failure"));
        QVERIFY(item);
        auto* root = engine.rootObjects().first();
        const auto button = [item](const QString& text) -> QQuickItem* {
            QList<QQuickItem*> todo{item};
            while (!todo.isEmpty()) {
                auto* current = todo.takeFirst(); todo << current->childItems();
                if (current->property("placeholderText").toString() == QStringLiteral("https://drive.example.com"))
                    current->setProperty("text", QStringLiteral("https://drive.example.com"));
                if (current->property("text").toString() == text && current->metaObject()->indexOfSignal("clicked()") >= 0) return current;
            }
            return nullptr;
        };
        QTRY_COMPARE(client.accountID(), QStringLiteral("one"));
        QTRY_COMPARE(client.workspaces().size(), 1);
        const auto originalStatus = client.status();
        const auto originalWorkspaces = client.workspaces();
        QCOMPARE(client.error(), QString());
        QVERIFY(button(QStringLiteral("Add account")));
        QVERIFY(QMetaObject::invokeMethod(button(QStringLiteral("Add account")), "clicked"));
        QVERIFY(root->property("addingAccount").toBool());
        core.addError = QStringLiteral("approval refused");
        auto* link = button(QStringLiteral("Link")); QVERIFY(link);
        for (int attempt = 1; attempt <= 2; ++attempt) {
            QTRY_VERIFY(link->property("enabled").toBool());
            QVERIFY(QMetaObject::invokeMethod(link, "clicked"));
            QTRY_COMPARE(core.methods.count(QStringLiteral("Core.AddAccount")), attempt);
            QTRY_VERIFY(!client.linking());
            QCOMPARE(client.error(), core.addError);
            QVERIFY(root->property("addingAccount").toBool());
            QVERIFY(link->isVisible());
            QCOMPARE(client.accountID(), QStringLiteral("one"));
            QCOMPARE(client.status(), originalStatus);
            QCOMPARE(client.workspaces(), originalWorkspaces);
            QVERIFY(!core.methods.contains(QStringLiteral("Core.Link")));
            for (const auto& req : core.requests) if (req.value(QStringLiteral("method")) == QStringLiteral("Core.AddAccount"))
                QVERIFY(!req.value(QStringLiteral("params")).toArray().first().toObject().contains(QStringLiteral("AccountID")));
        }
        auto* cancel = button(QStringLiteral("Cancel adding account")); QVERIFY(cancel);
        QVERIFY(QMetaObject::invokeMethod(cancel, "clicked"));
        QVERIFY(!root->property("addingAccount").toBool());
        QVERIFY(!link->isVisible());
        QCOMPARE(client.accountID(), QStringLiteral("one"));
        QVERIFY(QMetaObject::invokeMethod(button(QStringLiteral("Add account")), "clicked"));
        core.addError.clear();
        core.addedAccount = {{QStringLiteral("ID"), QStringLiteral("two")}};
        core.accounts.append(core.addedAccount);
        core.workspaces = {QJsonObject{{QStringLiteral("ID"), QStringLiteral("b")}, {QStringLiteral("Name"), QStringLiteral("B")}, {QStringLiteral("Chosen"), true}}};
        QTRY_VERIFY(link->property("enabled").toBool());
        QVERIFY(QMetaObject::invokeMethod(link, "clicked"));
        QTRY_COMPARE(client.accountID(), QStringLiteral("two"));
        QTRY_VERIFY(!client.linking());
        QVERIFY(!root->property("addingAccount").toBool());
        QCOMPARE(client.error(), QString());
        QTRY_COMPARE(client.workspaces().size(), 1);
        QTRY_COMPARE(client.workspaces().first().toMap().value(QStringLiteral("ID")).toString(), QStringLiteral("b"));
        QVERIFY2(m_warnings.isEmpty(), qPrintable(m_warnings.join(QLatin1Char('\n'))));
    }

    void unlinked()
    {
        QTemporaryDir dir;
        const QString socket = dir.filePath(QStringLiteral("s"));
        FakeCore core(socket);
        core.status = {{QStringLiteral("Linked"), false}, {QStringLiteral("State"), QStringLiteral("unlinked")}};
        core.conflicts = {};
        show(core, socket, QStringLiteral("unlinked"));
    }

    // A plain 401, or no credential in the keyring: the sign-in card instead of the link form.
    void signedOut()
    {
        QTemporaryDir dir;
        const QString socket = dir.filePath(QStringLiteral("s"));
        FakeCore core(socket);
        core.status = {{QStringLiteral("Linked"), false}, {QStringLiteral("State"), QStringLiteral("signed_out")},
                       {QStringLiteral("Server"), QStringLiteral("https://drive.example.com")}};
        core.conflicts = {};
        show(core, socket, QStringLiteral("signed-out"));
    }

    void linked()
    {
        QTemporaryDir dir;
        const QString socket = dir.filePath(QStringLiteral("s"));
        FakeCore core(socket);
        fillLinked(core);
        show(core, socket, QStringLiteral("linked"));
    }

    // Each theme pair and half renders without warnings: the main window, the Appearance page and
    // the link form.
    void themes_data()
    {
        QTest::addColumn<QString>("pair");
        QTest::addColumn<QString>("mode");
        QTest::addColumn<QString>("shot");
        QTest::newRow("busnes light") << "busnes-pair" << "light" << "busnes-light";
        QTest::newRow("busnes dark") << "busnes-pair" << "dark" << "busnes-dark";
        for (const ThemePair& p : themePairs())
            for (const char* mode : {"light", "dark"})
                if (p.id != QLatin1String("busnes-pair"))
                    QTest::newRow(qPrintable(p.id + QLatin1Char(' ') + QLatin1String(mode)))
                        << p.id << QString::fromLatin1(mode) << QString(p.id.chopped(5) + QLatin1Char('-') + QLatin1String(mode));
    }

    void themes()
    {
        QFETCH(QString, pair);
        QFETCH(QString, mode);
        QFETCH(QString, shot);
        m_appearance.setPair(pair);
        m_appearance.setMode(mode);
        QTemporaryDir dir;
        const QString socket = dir.filePath(QStringLiteral("s"));
        FakeCore core(socket);
        fillLinked(core);
        core.status[QStringLiteral("Error")] = QStringLiteral("Could not reach drive.example.com");
        CoreClient client(socket, QString());
        QQmlApplicationEngine engine;
        QVERIFY(render(engine, client, QStringLiteral("main-") + shot));
        auto* window = qobject_cast<QQuickWindow*>(engine.rootObjects().constFirst());
        QMetaObject::invokeMethod(window, "showAppearance");
        QTest::qWait(800);
        QVERIFY2(m_warnings.isEmpty(), qPrintable(m_warnings.join(QLatin1Char('\n'))));
        save(window, QStringLiteral("settings-") + shot);

        // The link form, in the same half.
        QTemporaryDir unlinkedDir;
        const QString unlinkedSocket = unlinkedDir.filePath(QStringLiteral("s"));
        FakeCore unlinkedCore(unlinkedSocket);
        unlinkedCore.status = {{QStringLiteral("Linked"), false}, {QStringLiteral("State"), QStringLiteral("unlinked")}};
        unlinkedCore.conflicts = {};
        CoreClient unlinkedClient(unlinkedSocket, QString());
        QQmlApplicationEngine unlinkedEngine;
        QVERIFY(render(unlinkedEngine, unlinkedClient, QStringLiteral("unlinked-") + shot));
        m_appearance.setPair(QStringLiteral("busnes-pair"));
        m_appearance.setMode(QStringLiteral("system"));
    }

private:
    static void fillLinked(FakeCore& core)
    {
        core.status = {{QStringLiteral("Linked"), true}, {QStringLiteral("State"), QStringLiteral("idle")},
                       {QStringLiteral("Server"), QStringLiteral("https://drive.example.com")},
                       {QStringLiteral("Workspaces"), QJsonArray{QJsonObject{{QStringLiteral("ID"), QStringLiteral("w1")}, {QStringLiteral("Name"), QStringLiteral("Docs")}, {QStringLiteral("HeldDeletes"), 26}}}}};
        core.workspaces = {QJsonObject{{QStringLiteral("ID"), QStringLiteral("w1")}, {QStringLiteral("Name"), QStringLiteral("Docs")}, {QStringLiteral("Chosen"), true}},
                           QJsonObject{{QStringLiteral("ID"), QStringLiteral("w2")}, {QStringLiteral("Name"), QStringLiteral("Projects")}, {QStringLiteral("Chosen"), false}}};
        core.conflicts = {QJsonObject{{QStringLiteral("Kind"), QStringLiteral("conflict")}, {QStringLiteral("Path"), QStringLiteral("report (conflict from laptop 2026-10-18).txt")}, {QStringLiteral("Detail"), QStringLiteral("edited here and on the server; both kept")}}};
    }

private slots:

    // Names and paths from the server render as the literal characters and load nothing.
    void markupStaysText()
    {
        const QString img = QStringLiteral("<img src=\"http://127.0.0.1:9/leak.png\">");
        QTemporaryDir dir;
        const QString socket = dir.filePath(QStringLiteral("s"));
        FakeCore core(socket);
        core.status = {{QStringLiteral("Linked"), true}, {QStringLiteral("State"), QStringLiteral("idle")}, {QStringLiteral("Error"), img + QStringLiteral("error")},
                       {QStringLiteral("Workspaces"), QJsonArray{QJsonObject{{QStringLiteral("ID"), QStringLiteral("w1")}, {QStringLiteral("Name"), img + QStringLiteral("Docs")}, {QStringLiteral("HeldDeletes"), 26},
                                                                         {QStringLiteral("HeldReplaced"), true}, {QStringLiteral("AccessCheck"), true}, {QStringLiteral("Unuploaded"), 2}}}}};
        core.workspaces = {QJsonObject{{QStringLiteral("ID"), QStringLiteral("w1")}, {QStringLiteral("Name"), img + QStringLiteral("Docs")}, {QStringLiteral("Chosen"), true}}};
        core.conflicts = {QJsonObject{{QStringLiteral("Kind"), QStringLiteral("conflict")}, {QStringLiteral("Path"), img + QStringLiteral("<b>x</b>.txt")}, {QStringLiteral("Detail"), QStringLiteral("both kept")}}};
        CoreClient client(socket, QString());
        QQmlApplicationEngine engine;
        RecordingFactory nam;
        engine.setNetworkAccessManagerFactory(&nam);
        QQuickItem* top = render(engine, client, QStringLiteral("markup"));
        QVERIFY(top);

        // What each text item shows: a TextEdit's plain content, a Text's text when plain.
        QStringList shown;
        QList<QQuickItem*> todo{top};
        while (!todo.isEmpty()) {
            QQuickItem* item = todo.takeFirst();
            todo << item->childItems();
            if (!item->isVisible())
                continue;
            if (item->inherits("QQuickTextEdit")) {
                QString text;
                QMetaObject::invokeMethod(item, "getText", Q_RETURN_ARG(QString, text), Q_ARG(int, 0), Q_ARG(int, item->property("length").toInt()));
                shown << text;
            } else if (item->property("textFormat").isValid()) {
                const QString text = item->property("text").toString();
                // Text.PlainText is 0; any other format must not carry the server's tags unescaped.
                if (item->property("textFormat").toInt() != 0)
                    QVERIFY2(!text.contains(QStringLiteral("<img")) && !text.contains(QStringLiteral("<b>")), qPrintable(QStringLiteral("rendered as markup: ") + text));
                shown << text;
            }
        }
        const QString all = shown.join(QLatin1Char('\n'));
        for (const QString& literal : {img + QStringLiteral("<b>x</b>.txt"), img + QStringLiteral("Docs"), img + QStringLiteral("error"), QStringLiteral("are missing or changed"), QStringLiteral("Use what is here")})
            QVERIFY2(all.contains(literal), qPrintable(QStringLiteral("not shown literally: ") + literal + QStringLiteral("\n--\n") + all));
        QVERIFY2(nam.requests.isEmpty(), qPrintable(nam.requests.join(QLatin1Char(' '))));
    }
};

QTEST_MAIN(TestQml)
#include "tst_qml.moc"
