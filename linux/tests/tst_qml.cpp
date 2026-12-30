#include "Appearance.h"
#include "Autostart.h"
#include "Brand.h"
#include "CoreClient.h"
#include "Device.h"
#include "FakeCore.h"
#include "FileBrowser.h"
#include "Portal.h"

#include <KLocalizedQmlContext>
#include <KLocalizedString>

#ifdef HAVE_BREEZE_ICONS
#include <BreezeIcons>
#endif

#include <QDateTime>
#include <QDirIterator>
#include <QFile>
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

// Records what the app asks of the desktop, and answers at once.
class FakePortal : public Portal
{
public:
    QStringList opened; // "path ask writable"
    QStringList chosen;
    QString error;
    void openFile(const QString& path, bool ask, bool writable, std::function<void(const QString&)> done) override
    {
        opened << QStringLiteral("%1 %2 %3").arg(path).arg(ask).arg(writable);
        done(error);
    }
    void chooseFiles(const QString&, std::function<void(const QStringList&, const QString&)> done) override { done(chosen, {}); }
    int cancelled = 0;
    void cancel() override { ++cancelled; }
};

// Loads the real Main.qml against a fake core and fails on any QML warning. With
// KYDRIVE_SHOT_DIR set it also saves each state as a PNG: 1280x800, and the phone sizes.
class TestQml : public QObject
{
    Q_OBJECT
private:
    QTemporaryDir m_settingsDir;
    QSettings m_settings{m_settingsDir.filePath(QStringLiteral("kydrive.ini")), QSettings::IniFormat};
    Appearance m_appearance{&m_settings};
    Autostart m_autostart{m_settingsDir.filePath(QStringLiteral("autostart/com.kysecurity.drive.desktop")), QStringLiteral("kydrive-desktop"), false};
    QStringList m_warnings;
    // KI18n reports a call with a missing or surplus argument, which shows a broken sentence.
    inline static QStringList s_i18n;
    inline static QtMessageHandler s_next = nullptr;
    QSize m_size; // the window's, when a test sets one
    QString m_device = QStringLiteral("computer");
    FakePortal m_portal;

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
        engine.rootContext()->setContextProperty(QStringLiteral("deviceWord"), m_device);
        engine.rootContext()->setContextProperty(QStringLiteral("Files"), new FileBrowser(&client, &m_portal, &engine));
        engine.rootContext()->setContextProperty(QStringLiteral("legal"), legalFooter());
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
        if (!m_size.isEmpty())
            window->resize(m_size);
        else if (!qEnvironmentVariable("KYDRIVE_SHOT_DIR").isEmpty())
            window->resize(1280, 800);
        window->show();
        if (!QTest::qWaitForWindowExposed(window))
            return nullptr;
        QTest::qWait(500);
        // A busy compositor may map the window at its own size after the resize above.
        for (int i = 0; i < 10 && !m_size.isEmpty() && window->size() != m_size; ++i) {
            window->resize(m_size);
            QTest::qWait(200);
        }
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
    void initTestCase()
    {
        // As in main(): Qt decides once per process, at the first engine. The cache is this run's.
        qputenv("XDG_CACHE_HOME", QFile::encodeName(m_settingsDir.filePath(QStringLiteral("cache"))));
        keepNoCompiledScreens();
        s_next = qInstallMessageHandler([](QtMsgType type, const QMessageLogContext& context, const QString& message) {
            if (QByteArrayView(context.category).startsWith("kf.i18n") || message.startsWith(QLatin1String("kf.i18n")))
                s_i18n << message;
            s_next(type, context, message);
        });
        KLocalizedString::setApplicationDomain("kydrive-desktop");
#ifdef HAVE_BREEZE_ICONS
        BreezeIcons::initIcons();
#endif
    }
    void cleanup()
    {
        const QStringList i18n = std::exchange(s_i18n, {});
        QVERIFY2(i18n.isEmpty(), qPrintable(i18n.join(QLatin1Char('\n'))));
        m_size = QSize();
        m_device = QStringLiteral("computer");
        m_portal.opened.clear();
        m_portal.chosen.clear();
        m_portal.error.clear();
        m_appearance.setPair(defaultPair());
        m_appearance.setMode(QStringLiteral("system"));
    }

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
            const QString text = current->property("text").toString();
            if (current->isVisible() && (text == QStringLiteral("Link") || text == QStringLiteral("Sign in with Krotri Account")) && current->metaObject()->indexOfSignal("clicked()") >= 0)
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
        auto* link = button(KY_KROTRI ? QStringLiteral("Sign in with Krotri Account") : QStringLiteral("Link")); QVERIFY(link);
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

    void noScreenIsKeptForTheNextVersion()
    {
        QTemporaryDir dir;
        const QString socket = dir.filePath(QStringLiteral("s"));
        FakeCore core(socket);
        fillLinked(core);
        show(core, socket, QStringLiteral("linked"));
        const QDir cache(m_settingsDir.filePath(QStringLiteral("cache")));
        QStringList kept;
        for (QDirIterator it(cache.path(), {QStringLiteral("*.qmlc"), QStringLiteral("*.jsc")}, QDir::Files, QDirIterator::Subdirectories); it.hasNext();)
            kept << it.next();
        QVERIFY2(kept.isEmpty(), qPrintable(kept.join(QLatin1Char('\n'))));
        // main() asks for it too, before its engine.
        QFile main(QFINDTESTDATA("../src/main.cpp"));
        QVERIFY(main.open(QIODevice::ReadOnly));
        const QByteArray source = main.readAll();
        QVERIFY(source.contains("    keepNoCompiledScreens();"));
        QVERIFY(source.indexOf("keepNoCompiledScreens();") < source.indexOf("QQmlApplicationEngine engine;"));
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
        core.activityCreated = QDateTime::currentSecsSinceEpoch() - 60;
        show(core, socket, QStringLiteral("linked"));
    }

    // Each theme pair and half renders without warnings: the main window, the Appearance page and
    // the link form.
    void themes_data()
    {
        QTest::addColumn<QString>("pair");
        QTest::addColumn<QString>("mode");
        QTest::addColumn<QString>("shot");
        for (const ThemePair& p : themePairs())
            for (const char* mode : {"light", "dark"})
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
    }

    void phone_data()
    {
        QTest::addColumn<QSize>("size");
        QTest::addColumn<QString>("state");
        QTest::addColumn<QString>("mode");
        for (const char* state : {"unlinked", "linked", "signed_out", "revoked"})
            for (const char* mode : {"light", "dark"}) {
                QTest::addRow("portrait %s %s", state, mode) << QSize(360, 720) << QString::fromLatin1(state) << QString::fromLatin1(mode);
                QTest::addRow("landscape %s %s", state, mode) << QSize(720, 360) << QString::fromLatin1(state) << QString::fromLatin1(mode);
            }
    }

    // Phosh and Plasma Mobile: without a tray, a menu or a mouse, every function is a control on
    // the page, at least 44px high, and nothing is cut off or wider than the screen.
    void phone()
    {
        QFETCH(QSize, size);
        QFETCH(QString, state);
        QFETCH(QString, mode);
        m_size = size;
        m_device = QStringLiteral("phone");
        m_appearance.setMode(mode);
        QTemporaryDir dir;
        FakeCore core(dir.filePath(QStringLiteral("s")));
        const bool linked = state == QLatin1String("linked");
        if (linked) {
            fillLinked(core);
            core.accounts = {QJsonObject{{QStringLiteral("ID"), QStringLiteral("one")}, {QStringLiteral("User"), QStringLiteral("alexandra.long-name@example.com")},
                                         {QStringLiteral("Server"), QStringLiteral("https://drive.example.com")}, {QStringLiteral("OrgID"), QStringLiteral("example-organisation")}}};
            core.workspaces.append(QJsonObject{{QStringLiteral("ID"), QStringLiteral("w3")}, {QStringLiteral("Name"), QStringLiteral("Quarterly planning and board papers 2026, shared")}, {QStringLiteral("Chosen"), true}});
            core.status[QStringLiteral("Error")] = QStringLiteral("Could not reach drive.example.com");
            // The other two questions about deletes: a folder that is another one, and one that is missing.
            QJsonArray held = core.status[QStringLiteral("Workspaces")].toArray();
            held.append(QJsonObject{{QStringLiteral("ID"), QStringLiteral("w4")}, {QStringLiteral("Name"), QStringLiteral("Replaced")}, {QStringLiteral("HeldDeletes"), 1}, {QStringLiteral("HeldReplaced"), true}});
            held.append(QJsonObject{{QStringLiteral("ID"), QStringLiteral("w5")}, {QStringLiteral("Name"), QStringLiteral("Missing")}, {QStringLiteral("HeldDeletes"), 3}, {QStringLiteral("HeldMissing"), true}});
            core.status[QStringLiteral("Workspaces")] = held;
            core.activityCreated = QDateTime::currentSecsSinceEpoch() - 60;
            core.activityMessage = QStringLiteral("Lost access to Quarterly planning and board papers 2026; its files here were moved to Unsynced");
        } else {
            core.conflicts = {};
            core.status = {{QStringLiteral("Linked"), false}, {QStringLiteral("State"), state},
                           {QStringLiteral("Server"), state == QLatin1String("unlinked") ? QString() : QStringLiteral("https://drive.example.com")}};
        }
        CoreClient client(dir.filePath(QStringLiteral("s")), QString());
        QQmlApplicationEngine engine;
        const QString shot = QStringLiteral("phone-%1x%2-%3-%4").arg(size.width()).arg(size.height()).arg(state, mode);
        QVERIFY(render(engine, client, shot));
        auto* window = qobject_cast<QQuickWindow*>(engine.rootObjects().constFirst());
        QTRY_COMPARE(window->size(), size); // a compositor may take a moment
        checkFits(window, shot);

        QStringList expected{QStringLiteral("Start at login"), QStringLiteral("Appearance"), QStringLiteral("Quit")};
        if (linked)
            expected << QStringLiteral("Open folder") << QStringLiteral("Open in browser") << QStringLiteral("Pause") << QStringLiteral("Unlink…")
                     << QStringLiteral("Apply") << QStringLiteral("Add account") << QStringLiteral("Restore them")
                     << QStringLiteral("Clear notices") << QStringLiteral("Use what is here");
        else
            expected << (state == QLatin1String("signed_out") ? QStringLiteral("Sign in again")
                         : KY_KROTRI && state == QLatin1String("unlinked") ? QStringLiteral("Sign in with Krotri Account") : QStringLiteral("Link"));
        for (const QString& text : expected)
            QVERIFY2(control(window, text), qPrintable(QStringLiteral("not on the page: ") + text));
        // Nothing on a phone calls it a computer.
        for (QQuickItem* item : visibleItems(window))
            for (const char* p : {"text", "placeholderText"})
                QVERIFY2(!item->property(p).toString().contains(QStringLiteral("computer"), Qt::CaseInsensitive), qPrintable(item->property(p).toString()));

        // The end of the page, then each dialog.
        QQuickItem* flick = flickable(window);
        QVERIFY(flick);
        flick->setProperty("contentY", flick->property("originY").toReal() + qMax(0.0, flick->property("contentHeight").toReal() + flick->property("bottomMargin").toReal() - flick->height()));
        QTest::qWait(100);
        save(window, shot + QStringLiteral("-end"));
        // Clicked as a finger would: a row's click must reach the action.
        QVERIFY(QMetaObject::invokeMethod(control(window, QStringLiteral("Appearance")), "click"));
        QTest::qWait(400);
        checkFits(window, shot + QStringLiteral(" appearance"));
        QVERIFY(control(window, QStringLiteral("Match system")));
        save(window, shot + QStringLiteral("-appearance"));
        // Every theme can be tapped, and only this brand's are offered.
        for (const ThemePair& p : themePairs()) {
            QQuickItem* radio = control(window, p.name);
            QVERIFY2(radio, qPrintable(p.name));
            QCOMPARE(radio->property("checked").toBool(), p.id == defaultPair());
        }
        QVERIFY(QMetaObject::invokeMethod(control(window, themePairs().at(1).name), "click"));
        QCOMPARE(m_appearance.pair(), themePairs().at(1).id);
        m_appearance.setPair(defaultPair());
        if (linked) {
            QVERIFY(QMetaObject::invokeMethod(control(window, QStringLiteral("Close")), "clicked"));
            QTest::qWait(400);
            QVERIFY(QMetaObject::invokeMethod(control(window, QStringLiteral("Unlink…")), "click"));
            QTest::qWait(400);
            checkFits(window, shot + QStringLiteral(" unlink"));
            save(window, shot + QStringLiteral("-unlink"));
            QVERIFY(QMetaObject::invokeMethod(control(window, QStringLiteral("Unlink")), "clicked"));
            QTRY_VERIFY(core.methods.contains(QStringLiteral("Core.RemoveAccount")));
        }
        QVERIFY2(m_warnings.isEmpty(), qPrintable(m_warnings.join(QLatin1Char('\n'))));
    }

    // The on-screen keyboard takes the lower half of the window: the field stays in view.
    void keyboardKeepsFieldInView()
    {
        m_size = QSize(360, 720);
        QTemporaryDir dir;
        FakeCore core(dir.filePath(QStringLiteral("s")));
        fillLinked(core); // a page long enough to push the form down
        CoreClient client(dir.filePath(QStringLiteral("s")), QString());
        QQmlApplicationEngine engine;
        QVERIFY(render(engine, client, QStringLiteral("phone-keyboard-before")));
        auto* window = qobject_cast<QQuickWindow*>(engine.rootObjects().constFirst());
        window->setProperty("addingAccount", true);
        QTest::qWait(100);
        QQuickItem* field = nullptr;
        for (QQuickItem* item : visibleItems(window))
            if (item->property("placeholderText").toString() == QStringLiteral("This computer's own name"))
                field = item;
        QVERIFY(field);
        window->requestActivate();
        field->forceActiveFocus();
        window->resize(360, 330);
        const auto inView = [&] {
            const QRectF r = field->mapRectToScene(QRectF(0, 0, field->width(), field->height()));
            return r.top() >= 44 && r.bottom() <= window->height();
        };
        QTRY_COMPARE(window->contentItem()->height(), 330.0);
        QTRY_VERIFY(inView());
        QVERIFY(field->hasActiveFocus());
        save(window, QStringLiteral("phone-keyboard"));
    }

    // Krotri offers its own sign-in first, a self-hosted server second, and shows the legal
    // links; Ky asks for the address and has no hosted service's links to show.
    void brandSignIn()
    {
        m_size = QSize(360, 720);
        m_device = QStringLiteral("phone");
        QTemporaryDir dir;
        FakeCore core(dir.filePath(QStringLiteral("s")));
        core.status = {{QStringLiteral("Linked"), false}, {QStringLiteral("State"), QStringLiteral("unlinked")}};
        core.conflicts = {};
        CoreClient client(dir.filePath(QStringLiteral("s")), QString());
        QQmlApplicationEngine engine;
        QVERIFY(render(engine, client, QStringLiteral("phone-sign-in")));
        auto* window = qobject_cast<QQuickWindow*>(engine.rootObjects().constFirst());
        QTRY_COMPARE(window->size(), m_size);
        QQuickItem* address = nullptr;
        QQuickItem* line = nullptr;
        for (QQuickItem* item : visibleItems(window)) {
            if (item->property("placeholderText").toString() == QStringLiteral("https://drive.example.com"))
                address = item;
            if (item->property("text").toString() == legalFooter().value(QStringLiteral("line")).toString())
                line = item;
        }
        QVERIFY(line);
        QCOMPARE(line->property("lineCount").toInt(), 1);
#if KY_KROTRI
        QQuickItem* link = control(window, QStringLiteral("Sign in with Krotri Account"));
        QVERIFY(link);
        QCOMPARE(line->property("text").toString(), QStringLiteral("Krotri, built on Ky\u00a0Technologies."));
        QVERIFY(!address);
        QQuickItem* eula = control(window, QStringLiteral("EULA"));
        QQuickItem* privacy = control(window, QStringLiteral("Privacy Policy"));
        QVERIFY(eula && privacy);
        QCOMPARE(eula->property("url").toString(), QStringLiteral("https://krotri.com/eula.html"));
        QCOMPARE(privacy->property("url").toString(), QStringLiteral("https://krotri.com/privacy.html"));
        // Directly above the line.
        QCOMPARE(eula->mapToScene(QPointF(0, eula->height())).y(), line->mapToScene(QPointF(0, 0)).y());
        QVERIFY(link->isEnabled());
        QVERIFY(QMetaObject::invokeMethod(link, "clicked"));
        QTRY_VERIFY(core.methods.contains(QStringLiteral("Core.Link")));
        QCOMPARE(core.last(QStringLiteral("Core.Link"))[QStringLiteral("Server")].toString(), QStringLiteral("https://drive.krotri.app"));
        QVERIFY(!core.last(QStringLiteral("Core.Link"))[QStringLiteral("SelfHosted")].toBool());
        QTRY_VERIFY(!client.linking());

        // The second choice asks for an address; the core judges it, told that it was typed.
        QVERIFY(!control(window, QStringLiteral("Link")));
        QVERIFY(QMetaObject::invokeMethod(control(window, QStringLiteral("Use a self-hosted server")), "click"));
        QVERIFY(!control(window, QStringLiteral("Sign in with Krotri Account")));
        for (QQuickItem* item : visibleItems(window))
            if (item->property("placeholderText").toString() == QStringLiteral("https://drive.example.com"))
                address = item;
        QVERIFY(address);
        QQuickItem* own = control(window, QStringLiteral("Link"));
        QVERIFY(own && !own->isEnabled());
        save(window, QStringLiteral("phone-self-hosted"));
        checkFits(window, QStringLiteral("self-hosted"));
        address->setProperty("text", QStringLiteral("https://Drive.\uFF4Brotri.app"));
        core.methods.clear();
        core.errors[QStringLiteral("Core.AddAccount")] = QStringLiteral("this address signs in with Krotri Account; use Krotri Account instead");
        window->setProperty("addingAccount", true); // the fake answers this one with an error
        QVERIFY(QMetaObject::invokeMethod(own, "click"));
        QTRY_VERIFY(core.methods.contains(QStringLiteral("Core.AddAccount")));
        QCOMPARE(core.last(QStringLiteral("Core.AddAccount"))[QStringLiteral("Server")].toString(), QStringLiteral("https://drive.krotri.app"));
        QVERIFY(core.last(QStringLiteral("Core.AddAccount"))[QStringLiteral("SelfHosted")].toBool());
        QTRY_COMPARE(client.error(), core.errors[QStringLiteral("Core.AddAccount")]);
        QTest::qWait(100);
        save(window, QStringLiteral("phone-self-hosted-refused"));
        QVERIFY(address->isVisible()); // the form and what was typed stay
        QVERIFY(QMetaObject::invokeMethod(control(window, QStringLiteral("Use Krotri Account instead")), "click"));
        QVERIFY(control(window, QStringLiteral("Sign in with Krotri Account")));
        QCOMPARE(client.error(), QString());
#else
        QQuickItem* link = control(window, QStringLiteral("Link"));
        QVERIFY(link);
        QVERIFY(!control(window, QStringLiteral("Use a self-hosted server")));
        QVERIFY(address);
        QVERIFY(!control(window, QStringLiteral("EULA")));
        QVERIFY(!link->isEnabled()); // no address yet
        // Every address here is typed, so the core refuses Krotri's, however it is spelled.
        address->setProperty("text", QStringLiteral("https://Drive.\uFF4Brotri.app"));
        QVERIFY(QMetaObject::invokeMethod(link, "click"));
        QTRY_VERIFY(core.methods.contains(QStringLiteral("Core.Link")));
        QCOMPARE(core.last(QStringLiteral("Core.Link"))[QStringLiteral("Server")].toString(), QStringLiteral("https://drive.krotri.app"));
        QVERIFY(core.last(QStringLiteral("Core.Link"))[QStringLiteral("SelfHosted")].toBool());
#endif
    }

private:
    static QJsonObject entry(const QString& path, const QString& state, qint64 size = -1)
    {
        return {{QStringLiteral("Name"), path.section(QLatin1Char('/'), -1)}, {QStringLiteral("Path"), path}, {QStringLiteral("ID"), QStringLiteral("id of ") + path}, {QStringLiteral("Folder"), size < 0},
                {QStringLiteral("Size"), qMax<qint64>(size, 0)}, {QStringLiteral("Modified"), 1790000000 + size}, {QStringLiteral("State"), state}};
    }
    static QJsonObject folder(const QJsonArray& entries, bool readOnly = false)
    {
        return {{QStringLiteral("ReadOnly"), readOnly}, {QStringLiteral("Entries"), entries}};
    }
    static void fillFiles(FakeCore& core)
    {
        fillLinked(core);
        core.accounts = {QJsonObject{{QStringLiteral("ID"), QStringLiteral("one")}, {QStringLiteral("User"), QStringLiteral("alexandra@example.com")}, {QStringLiteral("Server"), QStringLiteral("https://drive.example.com")}}};
        core.status[QStringLiteral("Workspaces")] = QJsonArray{QJsonObject{{QStringLiteral("ID"), QStringLiteral("w1")}, {QStringLiteral("Name"), QStringLiteral("Team Docs")}}};
        core.files = {
            {QString(), folder({entry(QStringLiteral("Board"), QStringLiteral("waiting")), entry(QStringLiteral("Archive"), QStringLiteral("synced")),
                                entry(QStringLiteral("Budget 2027.xlsx"), QStringLiteral("synced"), 48213), entry(QStringLiteral("Annual report with a really rather long name, final version 3.pdf"), QStringLiteral("download"), 5242880),
                                entry(QStringLiteral("Meeting notes.md"), QStringLiteral("waiting"), 812), entry(QStringLiteral("<b>bold</b><img src='http://x.invalid/i'>.txt"), QStringLiteral("synced"), 3),
                                entry(QStringLiteral("bad name?.txt"), QStringLiteral("refused"), 10)})},
            {QStringLiteral("Board"), folder({entry(QStringLiteral("Board/minutes.txt"), QStringLiteral("waiting"), 99)})},
            {QStringLiteral("Archive"), folder({})}};
    }

    // The names on the file page, in order.
    static QStringList names(QQuickWindow* window)
    {
        QStringList out;
        QList<QQuickItem*> rows;
        for (QQuickItem* item : visibleItems(window))
            if (item->property("modelData").toMap().contains(QStringLiteral("State")) && item->property("here").isValid())
                rows << item;
        std::sort(rows.begin(), rows.end(), [](QQuickItem* a, QQuickItem* b) { return a->y() < b->y(); });
        for (QQuickItem* r : std::as_const(rows))
            out << r->property("modelData").toMap().value(QStringLiteral("Name")).toString();
        return out;
    }
    static QQuickItem* row(QQuickWindow* window, const QString& name)
    {
        for (QQuickItem* item : visibleItems(window))
            if (item->property("here").isValid() && item->property("modelData").toMap().value(QStringLiteral("Name")).toString() == name)
                return item;
        return nullptr;
    }
    static bool shows(QQuickWindow* window, const QString& part)
    {
        for (QQuickItem* item : visibleItems(window))
            if (item->property("text").toString().contains(part))
                return true;
        return false;
    }
    // Clicks as a finger would, and lets a dialog or page settle.
    static bool click(QQuickItem* item)
    {
        const bool ok = item && item->isEnabled() && QMetaObject::invokeMethod(item, "click");
        QTest::qWait(400);
        return ok;
    }

private slots:
    void files_data()
    {
        QTest::addColumn<QSize>("size");
        QTest::addColumn<QString>("mode");
        for (const char* mode : {"light", "dark"}) {
            QTest::addRow("portrait %s", mode) << QSize(360, 720) << QString::fromLatin1(mode);
            QTest::addRow("landscape %s", mode) << QSize(720, 360) << QString::fromLatin1(mode);
            QTest::addRow("desktop %s", mode) << QSize(1280, 800) << QString::fromLatin1(mode);
        }
    }

    // The file browser on each screen: into a folder and back, search, sort, and every action.
    void files()
    {
        QFETCH(QSize, size);
        QFETCH(QString, mode);
        m_size = size;
        m_device = size.width() < 1000 ? QStringLiteral("phone") : QStringLiteral("computer");
        m_appearance.setMode(mode);
        QTemporaryDir dir;
        FakeCore core(dir.filePath(QStringLiteral("s")));
        fillFiles(core);
        core.filePath = QStringLiteral("/sync/Budget 2027.xlsx");
        CoreClient client(dir.filePath(QStringLiteral("s")), QString());
        QQmlApplicationEngine engine;
        RecordingFactory nam;
        engine.setNetworkAccessManagerFactory(&nam);
        const QString shot = QStringLiteral("files-%1x%2-%3").arg(size.width()).arg(size.height()).arg(mode);
        QVERIFY(render(engine, client, shot + QStringLiteral("-main")));
        auto* window = qobject_cast<QQuickWindow*>(engine.rootObjects().constFirst());
        QTRY_COMPARE(window->size(), size);
        const bool compact = size.width() < 450 || size.height() < 450;

        QTRY_VERIFY(control(window, QStringLiteral("Team Docs")));
        core.answerFiles = false;
        QVERIFY(click(control(window, QStringLiteral("Team Docs"))));
        QTRY_VERIFY(shows(window, QStringLiteral("Loading…")));
        save(window, shot + QStringLiteral("-loading"));
        core.answerFiles = true;
        QVERIFY(QMetaObject::invokeMethod(engine.rootContext()->contextProperty(QStringLiteral("Files")).value<QObject*>(), "reload"));
        // Folders first, then by name.
        const QStringList byName{QStringLiteral("Archive"), QStringLiteral("Board")};
        QTRY_COMPARE(names(window).mid(0, 2), byName);
        QTest::qWait(200);
        if (compact)
            checkFits(window, shot);
        save(window, shot);
        QVERIFY(nam.requests.isEmpty()); // a name is never markup

        // One still on the server has nothing to open; the rest say where they stand.
        if (QQuickItem* later = row(window, QStringLiteral("Annual report with a really rather long name, final version 3.pdf")))
            QVERIFY(!later->isEnabled());
        QVERIFY(shows(window, QStringLiteral("Has changes to upload")));

        // Search, in this folder only.
        QQuickItem* search = nullptr;
        for (QQuickItem* item : visibleItems(window))
            if (item->property("placeholderText").toString() == QStringLiteral("Search this folder"))
                search = item;
        QVERIFY(search);
        search->setProperty("text", QStringLiteral("BUDGET"));
        QTRY_COMPARE(names(window), QStringList{QStringLiteral("Budget 2027.xlsx")});
        QVERIFY(click(row(window, QStringLiteral("Budget 2027.xlsx"))));
        QTRY_COMPARE(m_portal.opened, QStringList{QStringLiteral("/sync/Budget 2027.xlsx 0 1")});
        QCOMPARE(core.last(QStringLiteral("Core.FilePath"))[QStringLiteral("Path")].toString(), QStringLiteral("Budget 2027.xlsx"));
        const QString which = QStringLiteral("id of Budget 2027.xlsx"); // every action says which item it is for
        QCOMPARE(core.last(QStringLiteral("Core.FilePath"))[QStringLiteral("Item")].toString(), which);

        // Its menu: share, rename, delete.
        const QString menu = QStringLiteral("Actions for Budget 2027.xlsx");
        QVERIFY(click(control(window, menu)));
        if (compact)
            checkFits(window, shot + QStringLiteral(" menu"));
        save(window, shot + QStringLiteral("-menu"));
        // Nothing hints at a scroll, so the last action must be in view.
        QVERIFY(!clipped(control(window, QStringLiteral("Delete…"))));
        QVERIFY(click(control(window, QStringLiteral("Share with another app…"))));
        QTRY_COMPARE(m_portal.opened.value(1), QStringLiteral("/sync/Budget 2027.xlsx 1 0")); // the app list, read only
        QCOMPARE(core.last(QStringLiteral("Core.FilePath"))[QStringLiteral("Item")].toString(), which);
        // The page still shows the folder as it was listed, but the core now says read only, or
        // does not say: the file is opened to read.
        for (const QJsonValue& now : {QJsonValue(false), QJsonValue(QJsonValue::Undefined)}) {
            core.writable = now;
            const int before = m_portal.opened.size();
            QVERIFY(click(row(window, QStringLiteral("Budget 2027.xlsx"))));
            QTRY_COMPARE(m_portal.opened.size(), before + 1);
            QCOMPARE(m_portal.opened.last(), QStringLiteral("/sync/Budget 2027.xlsx 0 0"));
        }
        core.writable = true;
        QVERIFY(click(control(window, menu)));
        QVERIFY(click(control(window, QStringLiteral("Rename…"))));
        QQuickItem* name = window->activeFocusItem();
        QVERIFY(name);
        QCOMPARE(name->property("text").toString(), QStringLiteral("Budget 2027.xlsx"));
        QCOMPARE(name->property("selectedText").toString(), QStringLiteral("Budget 2027"));
        QVERIFY(!control(window, QStringLiteral("Rename"))->isEnabled()); // nothing changed yet
        if (compact)
            checkFits(window, shot + QStringLiteral(" rename"));
        save(window, shot + QStringLiteral("-rename"));
        name->setProperty("text", QStringLiteral("Budget 2028.xlsx"));
        QVERIFY(click(control(window, QStringLiteral("Rename"))));
        QTRY_COMPARE(core.last(QStringLiteral("Core.MoveFile"))[QStringLiteral("To")].toString(), QStringLiteral("Budget 2028.xlsx"));
        QCOMPARE(core.last(QStringLiteral("Core.MoveFile"))[QStringLiteral("Item")].toString(), which);
        QVERIFY(click(control(window, menu)));
        QVERIFY(click(control(window, QStringLiteral("Delete…"))));
        QVERIFY(shows(window, QStringLiteral("trash on the server")));
        QVERIFY(!core.methods.contains(QStringLiteral("Core.DeleteFile"))); // asked first
        if (compact)
            checkFits(window, shot + QStringLiteral(" delete"));
        save(window, shot + QStringLiteral("-delete"));
        core.errors[QStringLiteral("Core.DeleteFile")] = QStringLiteral("it is no longer on this device");
        // Another file gets the name while the question is open: the answer is still about the first one.
        const QJsonObject listed = core.files[QString()].toObject();
        QJsonArray now = listed[QStringLiteral("Entries")].toArray();
        for (QJsonValueRef e : now) {
            QJsonObject o = e.toObject();
            o[QStringLiteral("ID")] = QStringLiteral("another");
            e = o;
        }
        core.files[QString()] = folder(now);
        const int lists = core.methods.count(QStringLiteral("Core.Files"));
        QVERIFY(QMetaObject::invokeMethod(engine.rootContext()->contextProperty(QStringLiteral("Files")).value<QObject*>(), "reload"));
        QTRY_VERIFY(core.methods.count(QStringLiteral("Core.Files")) > lists);
        QTRY_COMPARE(row(window, QStringLiteral("Budget 2027.xlsx"))->property("modelData").toMap()[QStringLiteral("ID")].toString(), QStringLiteral("another"));
        core.files[QString()] = listed;
        QVERIFY(click(control(window, QStringLiteral("Delete"))));
        QTRY_COMPARE(core.last(QStringLiteral("Core.DeleteFile"))[QStringLiteral("Path")].toString(), QStringLiteral("Budget 2027.xlsx"));
        QCOMPARE(core.last(QStringLiteral("Core.DeleteFile"))[QStringLiteral("Item")].toString(), which);
        QTRY_VERIFY(shows(window, QStringLiteral("it is no longer on this device"))); // a refusal is shown
        QVERIFY(click(control(window, QStringLiteral("Close"))));

        // Move it into Archive, which is empty.
        QVERIFY(click(control(window, menu)));
        QVERIFY(click(control(window, QStringLiteral("Move…"))));
        QQuickItem* here = control(window, QStringLiteral("Move here"));
        QVERIFY(here && !here->isEnabled()); // it is here already
        QVERIFY(!control(window, QStringLiteral("Add files")));
        QVERIFY(click(row(window, QStringLiteral("Archive"))));
        QTRY_VERIFY(shows(window, QStringLiteral("This folder is empty.")));
        if (compact)
            checkFits(window, shot + QStringLiteral(" move"));
        save(window, shot + QStringLiteral("-move"));
        QVERIFY(click(control(window, QStringLiteral("Move here"))));
        QTRY_COMPARE(core.last(QStringLiteral("Core.MoveFile"))[QStringLiteral("To")].toString(), QStringLiteral("Archive/Budget 2027.xlsx"));
        QCOMPARE(core.last(QStringLiteral("Core.MoveFile"))[QStringLiteral("Item")].toString(), which);
        save(window, shot + QStringLiteral("-empty"));

        // Add from the desktop's file dialog into the folder in view; a name search finds nothing.
        m_portal.chosen = QStringList{QStringLiteral("/doc/a.jpg"), QStringLiteral("/doc/b.jpg")};
        QVERIFY(click(control(window, QStringLiteral("Add files"))));
        QTRY_COMPARE(core.methods.count(QStringLiteral("Core.AddFile")), 2);
        QCOMPARE(core.last(QStringLiteral("Core.AddFile"))[QStringLiteral("Path")].toString(), QStringLiteral("Archive"));
        QCOMPARE(core.last(QStringLiteral("Core.AddFile"))[QStringLiteral("Source")].toString(), QStringLiteral("/doc/b.jpg"));
        search->setProperty("text", QStringLiteral("zzz"));
        QTRY_VERIFY(shows(window, QStringLiteral("Nothing here is named “zzz”.")));

        // Back up; by size; an error can be retried; back out to the main page.
        QVERIFY(click(control(window, QStringLiteral("Back"))));
        QTRY_COMPARE(names(window).mid(0, 2), byName);
        QVERIFY(click(control(window, QStringLiteral("Sort"))));
        QVERIFY(click(control(window, QStringLiteral("Largest first"))));
        save(window, shot + QStringLiteral("-sort"));
        QVERIFY(click(control(window, QStringLiteral("Close"))));
        QTRY_COMPARE(names(window).value(2), QStringLiteral("Annual report with a really rather long name, final version 3.pdf"));
        core.status[QStringLiteral("State")] = QStringLiteral("error");
        client.refresh();
        QTRY_VERIFY(shows(window, QStringLiteral("is not syncing right now")));
        save(window, shot + QStringLiteral("-offline"));
        core.errors[QStringLiteral("Core.Files")] = QStringLiteral("it is no longer on this device");
        QVERIFY(click(row(window, QStringLiteral("Archive"))));
        QTRY_VERIFY(control(window, QStringLiteral("Try again")));
        save(window, shot + QStringLiteral("-error"));
        core.errors.clear();
        QVERIFY(click(control(window, QStringLiteral("Try again"))));
        QTRY_VERIFY(shows(window, QStringLiteral("This folder is empty.")));
        QVERIFY(click(control(window, QStringLiteral("Back"))));
        QVERIFY(click(control(window, QStringLiteral("Back"))));
        QTRY_VERIFY(control(window, QStringLiteral("Add account")));
        QVERIFY2(m_warnings.isEmpty(), qPrintable(m_warnings.join(QLatin1Char('\n'))));
    }

    // In a workspace this account only reads there is nothing to change, and another account's
    // selection closes the page.
    void filesReadOnlyAndAccountChange()
    {
        m_size = QSize(360, 720);
        QTemporaryDir dir;
        FakeCore core(dir.filePath(QStringLiteral("s")));
        fillFiles(core);
        core.accounts.append(QJsonObject{{QStringLiteral("ID"), QStringLiteral("two")}});
        core.files[QString()] = folder({entry(QStringLiteral("Shared"), QStringLiteral("synced")), entry(QStringLiteral("mine.txt"), QStringLiteral("readonly"), 4)}, true);
        CoreClient client(dir.filePath(QStringLiteral("s")), QString());
        QQmlApplicationEngine engine;
        QVERIFY(render(engine, client, QStringLiteral("files-reader-main")));
        auto* window = qobject_cast<QQuickWindow*>(engine.rootObjects().constFirst());
        QTRY_VERIFY(control(window, QStringLiteral("Team Docs")));
        QVERIFY(click(control(window, QStringLiteral("Team Docs"))));
        QTRY_VERIFY(row(window, QStringLiteral("mine.txt")));
        save(window, QStringLiteral("files-reader"));
        QVERIFY(!control(window, QStringLiteral("Add files")));
        QVERIFY(!control(window, QStringLiteral("Actions for Shared")));
        QVERIFY(click(control(window, QStringLiteral("Actions for mine.txt"))));
        QVERIFY(control(window, QStringLiteral("Open")));
        for (const char* change : {"Rename…", "Move…", "Delete…"})
            QVERIFY(!control(window, QString::fromUtf8(change)));
        QVERIFY(click(control(window, QStringLiteral("Close"))));
        client.selectAccount(QStringLiteral("two"));
        QTRY_VERIFY(!row(window, QStringLiteral("mine.txt")));
        QTRY_VERIFY(control(window, QStringLiteral("Add account")));
        QVERIFY2(m_warnings.isEmpty(), qPrintable(m_warnings.join(QLatin1Char('\n'))));
    }

    // Alice's account goes and Bob's is selected, whatever she had open and however late the
    // core answers her: nothing of hers is left in the window, and his files open afresh.
    void nothingOfTheLastAccountStays_data()
    {
        QTest::addColumn<QString>("open");
        QTest::addColumn<QString>("bobsID");
        for (const char* open : {"menu", "rename", "delete", "move", "search", "loading", "unlink", "draft"})
            QTest::addRow("%s", open) << QString::fromLatin1(open) << QStringLiteral("two");
        // The first account's ID is reused by the next one linked in its place.
        for (const char* open : {"rename", "unlink"})
            QTest::addRow("%s, same ID", open) << QString::fromLatin1(open) << QStringLiteral("one");
    }
    void nothingOfTheLastAccountStays()
    {
        QFETCH(QString, open);
        QFETCH(QString, bobsID);
        m_size = QSize(360, 720);
        m_device = QStringLiteral("phone");
        QTemporaryDir dir;
        FakeCore core(dir.filePath(QStringLiteral("s")));
        // Both use the same workspace, so only the account tells their answers apart.
        const auto become = [&core](const QString& id, const QString& name) {
            core.accounts = {QJsonObject{{QStringLiteral("ID"), id}, {QStringLiteral("User"), name}, {QStringLiteral("Server"), QStringLiteral("https://drive.example.com")}}};
            core.status = {{QStringLiteral("Linked"), true}, {QStringLiteral("State"), QStringLiteral("idle")}, {QStringLiteral("Server"), QStringLiteral("https://drive.example.com")},
                           {QStringLiteral("Error"), name + QStringLiteral(" is over quota")},
                           {QStringLiteral("Workspaces"), QJsonArray{QJsonObject{{QStringLiteral("ID"), QStringLiteral("w1")}, {QStringLiteral("Name"), name + QStringLiteral(" docs")}}}}};
            core.workspaces = {QJsonObject{{QStringLiteral("ID"), QStringLiteral("w1")}, {QStringLiteral("Name"), name + QStringLiteral(" docs")}, {QStringLiteral("Chosen"), true}}};
            core.conflicts = {QJsonObject{{QStringLiteral("Kind"), QStringLiteral("conflict")}, {QStringLiteral("Path"), name + QStringLiteral(" (conflict).txt")}, {QStringLiteral("Detail"), QString()}}};
            core.files = {{QString(), folder({entry(name + QStringLiteral(".txt"), QStringLiteral("synced"), 5), entry(QStringLiteral("Both"), QStringLiteral("synced"))})}};
        };
        become(QStringLiteral("one"), QStringLiteral("alice"));
        CoreClient client(dir.filePath(QStringLiteral("s")), QString());
        QQmlApplicationEngine engine;
        QVERIFY(render(engine, client, QStringLiteral("account-alice")));
        auto* window = qobject_cast<QQuickWindow*>(engine.rootObjects().constFirst());
        QTRY_VERIFY(control(window, QStringLiteral("alice docs")));
        core.activityId = 8;
        core.activityMessage = QStringLiteral("Lost access to alice docs");
        client.refresh();
        QTRY_VERIFY(shows(window, QStringLiteral("Lost access to alice docs")));
        core.activityMessage = QStringLiteral("bob's own");
        const int cancelled = m_portal.cancelled;

        if (open == QLatin1String("unlink")) {
            QVERIFY(click(control(window, QStringLiteral("Unlink…"))));
            QVERIFY(shows(window, QStringLiteral("Unlink this phone?")));
        } else if (open == QLatin1String("draft")) {
            QVERIFY(click(control(window, QStringLiteral("Add account"))));
#if KY_KROTRI
            QVERIFY(click(control(window, QStringLiteral("Use a self-hosted server"))));
#endif
            for (QQuickItem* item : visibleItems(window))
                if (item->inherits("QQuickTextField"))
                    item->setProperty("text", QStringLiteral("alice.example.com"));
            QVERIFY(click(control(window, QStringLiteral("Cancel adding account"))));
        } else {
            QVERIFY(click(control(window, QStringLiteral("alice docs"))));
            QTRY_VERIFY(row(window, QStringLiteral("alice.txt")));
            if (open == QLatin1String("search")) {
                for (QQuickItem* item : visibleItems(window))
                    if (item->inherits("QQuickTextField"))
                        item->setProperty("text", QStringLiteral("alice"));
            } else if (open != QLatin1String("loading")) {
                QVERIFY(click(control(window, QStringLiteral("Actions for alice.txt"))));
                if (open != QLatin1String("menu"))
                    QVERIFY(click(control(window, open == QLatin1String("rename") ? QStringLiteral("Rename…") : open == QLatin1String("move") ? QStringLiteral("Move…") : QStringLiteral("Delete…"))));
            }
            // A listing is still on its way when she goes.
            core.answerFiles = false;
            QVERIFY(QMetaObject::invokeMethod(engine.rootContext()->contextProperty(QStringLiteral("Files")).value<QObject*>(), "reload"));
            QTRY_COMPARE(core.methods.last(), QStringLiteral("Core.Files"));
        }
        QVERIFY(!mentions(window, QStringLiteral("alice")).isEmpty());

        become(bobsID, QStringLiteral("bob"));
        client.refresh();
        QTRY_VERIFY(control(window, QStringLiteral("bob docs")));
        core.answerLate();
        core.answerFiles = true;
        QTest::qWait(400);
        QCOMPARE(mentions(window, QStringLiteral("alice")), QStringList());
        QVERIFY(!shows(window, QStringLiteral("Unlink this phone?"))); // it would now unlink Bob
        QVERIFY(m_portal.cancelled > cancelled); // the desktop's own dialogs go too

        QVERIFY(click(control(window, QStringLiteral("bob docs"))));
        QTRY_COMPARE(names(window), (QStringList{QStringLiteral("Both"), QStringLiteral("bob.txt")}));
        QVERIFY(!control(window, QStringLiteral("Move here")));
        QCOMPARE(mentions(window, QStringLiteral("alice")), QStringList());
        for (const char* changed : {"Core.MoveFile", "Core.DeleteFile", "Core.RemoveAccount"})
            QVERIFY(!core.methods.contains(QLatin1String(changed)));
        QVERIFY2(m_warnings.isEmpty(), qPrintable(m_warnings.join(QLatin1Char('\n'))));
    }

    // An encrypted workspace says that it is not supported and cannot be chosen.
    void encryptedWorkspace()
    {
        m_size = QSize(360, 720);
        m_device = QStringLiteral("phone");
        QTemporaryDir dir;
        FakeCore core(dir.filePath(QStringLiteral("s")));
        fillLinked(core);
        core.accounts = {QJsonObject{{QStringLiteral("ID"), QStringLiteral("one")}}};
        core.workspaces = {QJsonObject{{QStringLiteral("ID"), QStringLiteral("v")}, {QStringLiteral("Name"), QStringLiteral("Sealed")}, {QStringLiteral("Encrypted"), true}, {QStringLiteral("Chosen"), false}}};
        CoreClient client(dir.filePath(QStringLiteral("s")), QString());
        QQmlApplicationEngine engine;
        QVERIFY(render(engine, client, QStringLiteral("phone-encrypted")));
        auto* window = qobject_cast<QQuickWindow*>(engine.rootObjects().constFirst());
        QTRY_COMPARE(window->size(), m_size);
        QTRY_VERIFY(shows(window, QStringLiteral("Sealed (encrypted: not supported here)")));
        QVERIFY(shows(window, QStringLiteral("cannot read or sync encrypted files yet")));
        for (QQuickItem* item : visibleItems(window))
            if (item->property("checkState").isValid() && item->property("modelData").isNull())
                QVERIFY(!item->isEnabled() || item->property("text").toString() == QStringLiteral("Start at login"));
        checkFits(window, QStringLiteral("encrypted"));
        QQuickItem* flick = flickable(window);
        flick->setProperty("contentY", 420);
        QTest::qWait(100);
        save(window, QStringLiteral("phone-encrypted-list"));
        // One chosen before it was encrypted says what stays here, and so does a disk that cannot
        // take new files; both also in the file browser's terms.
        core.status[QStringLiteral("Workspaces")] = QJsonArray{
            QJsonObject{{QStringLiteral("ID"), QStringLiteral("v")}, {QStringLiteral("Name"), QStringLiteral("Sealed")}, {QStringLiteral("Encrypted"), true}, {QStringLiteral("Unuploaded"), 2}},
            QJsonObject{{QStringLiteral("ID"), QStringLiteral("w1")}, {QStringLiteral("Name"), QStringLiteral("Docs")}, {QStringLiteral("Unplaced"), 1}}};
        QTRY_VERIFY(shows(window, QStringLiteral("Sealed is encrypted, and this app cannot sync encrypted files yet. Its files stay on this phone; nothing is sent or received. 2 files added or edited here have not uploaded.")));
        QVERIFY(shows(window, QStringLiteral("1 new file of Docs is not here")));
        flick->setProperty("contentY", 0);
        QTest::qWait(100);
        checkFits(window, QStringLiteral("encrypted, chosen"));
        save(window, QStringLiteral("phone-encrypted-chosen"));
        QVERIFY2(m_warnings.isEmpty(), qPrintable(m_warnings.join(QLatin1Char('\n'))));
    }

private:
    // Every item shown, popups included.
    static QList<QQuickItem*> visibleItems(QQuickWindow* window)
    {
        QList<QQuickItem*> all, todo{window->contentItem()};
        while (!todo.isEmpty()) {
            QQuickItem* item = todo.takeFirst();
            if (!item->isVisible() || item->opacity() == 0)
                continue;
            todo << item->childItems();
            all << item;
        }
        return all;
    }

    // Every text held anywhere in the window that contains name: hidden items, closed dialogs
    // and fields count too.
    static QStringList mentions(QQuickWindow* window, const QString& name)
    {
        QStringList out;
        QSet<QObject*> seen;
        QList<QObject*> todo{window};
        while (!todo.isEmpty()) {
            QObject* o = todo.takeLast();
            if (!o || seen.contains(o))
                continue;
            seen << o;
            todo << o->children();
            if (const auto* item = qobject_cast<QQuickItem*>(o))
                for (QQuickItem* child : item->childItems())
                    todo << child;
            if (const auto* w = qobject_cast<QQuickWindow*>(o))
                todo << w->contentItem();
            for (const char* p : {"text", "title", "placeholderText", "workspaceName"})
                if (const QString text = o->property(p).toString(); text.contains(name))
                    out << QStringLiteral("%1.%2: %3").arg(QLatin1String(o->metaObject()->className()), QLatin1String(p), text);
        }
        return out;
    }

    // Whether part of item lies outside an ancestor that clips it, as below a scroll view's fold.
    static bool clipped(const QQuickItem* item)
    {
        const QRectF box = item->mapRectToScene(item->boundingRect());
        for (const QQuickItem* up = item->parentItem(); up; up = up->parentItem())
            if (up->clip() && !up->mapRectToScene(up->boundingRect()).adjusted(-1, -1, 1, 1).contains(box))
                return true;
        return false;
    }

    static bool isControl(const QQuickItem* item) { return item->inherits("QQuickAbstractButton") || item->inherits("QQuickTextField"); }

    static QQuickItem* control(QQuickWindow* window, const QString& text)
    {
        for (QQuickItem* item : visibleItems(window))
            if (isControl(item) && item->property("text").toString() == text)
                return item;
        return nullptr;
    }

    static QQuickItem* flickable(QQuickWindow* window)
    {
        QQuickItem* tallest = nullptr;
        for (QQuickItem* item : visibleItems(window))
            if (item->inherits("QQuickFlickable") && (!tallest || item->property("contentHeight").toReal() > tallest->property("contentHeight").toReal()))
                tallest = item;
        return tallest;
    }

    static void checkFits(QQuickWindow* window, const QString& where)
    {
        QStringList wrong;
        for (QQuickItem* item : visibleItems(window)) {
            const bool label = item->inherits("QQuickText") && !item->property("text").toString().isEmpty();
            if (!label && !isControl(item))
                continue;
            const QRectF r = item->mapRectToScene(QRectF(0, 0, item->width(), item->height()));
            const QString what = QStringLiteral("%1 \"%2\" at %3,%4 %5x%6").arg(QLatin1String(item->metaObject()->className()), item->property("text").toString())
                                     .arg(r.x()).arg(r.y()).arg(r.width()).arg(r.height());
            if (r.left() < 0 || r.right() > window->width())
                wrong << QStringLiteral("outside the window: ") + what;
            if (label && (item->property("truncated").toBool() || item->property("contentWidth").toReal() > item->width() + 1))
                wrong << QStringLiteral("cut off: ") + what;
            if (!label && r.height() < 44)
                wrong << QStringLiteral("too small to touch: ") + what;
        }
        QVERIFY2(wrong.isEmpty(), qPrintable(where + QLatin1Char('\n') + wrong.join(QLatin1Char('\n'))));
    }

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
