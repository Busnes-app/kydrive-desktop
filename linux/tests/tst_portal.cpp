#include "Portal.h"

#include <QDBusArgument>
#include <QDBusConnection>
#include <QDBusMessage>
#include <QDBusObjectPath>
#include <QDBusVirtualObject>
#include <QFile>
#include <QTemporaryDir>
#include <QTest>

#include <fcntl.h>
#include <optional>

// The portal as the Flatpak sees it: it records each request, reads the file it is handed, and
// answers with response and uris.
class FakePortal : public QDBusVirtualObject
{
public:
    struct Request {
        QString interface;
        QVariantMap options;
        QByteArray content;
        bool canWrite;
    };
    QList<Request> requests;
    uint response = 0;
    QStringList uris;
    bool refuse = false;
    bool hold = false; // the dialog stays open
    QStringList paths, closed;

    QString introspect(const QString&) const override { return {}; }
    bool handleMessage(const QDBusMessage& m, const QDBusConnection& bus) override
    {
        if (m.member() == QLatin1String("Close")) {
            closed << m.path();
            return bus.send(m.createReply());
        }
        if (m.member() != QLatin1String("OpenFile"))
            return false;
        if (refuse)
            return bus.send(m.createErrorReply(QDBusError::AccessDenied, QStringLiteral("not today")));
        const QVariantList args = m.arguments();
        Request r{m.interface(), qdbus_cast<QVariantMap>(args.last()), {}, false};
        if (args.value(1).canConvert<QDBusUnixFileDescriptor>()) {
            const int fd = args[1].value<QDBusUnixFileDescriptor>().fileDescriptor();
            r.canWrite = (fcntl(fd, F_GETFL) & O_ACCMODE) == O_RDWR;
            QFile f;
            if (f.open(fd, QIODevice::ReadOnly))
                r.content = f.readAll();
        }
        requests << r;
        const QString path = QStringLiteral("/org/freedesktop/portal/desktop/request/%1/%2")
                                 .arg(m.service().mid(1).replace(QLatin1Char('.'), QLatin1Char('_')), r.options.value(QStringLiteral("handle_token")).toString());
        paths << path;
        if (hold)
            return bus.send(m.createReply(QVariant::fromValue(QDBusObjectPath(path))));
        // The answer first: a fast portal may be quicker than its own reply.
        QDBusMessage s = QDBusMessage::createSignal(path, QStringLiteral("org.freedesktop.portal.Request"), QStringLiteral("Response"));
        s << response << QVariantMap{{QStringLiteral("uris"), uris}};
        bus.send(s);
        return bus.send(m.createReply(QVariant::fromValue(QDBusObjectPath(path))));
    }
};

class TestPortal : public QObject
{
    Q_OBJECT
    FakePortal m_fake;
    Portal m_portal;

    QString open(const QString& path, bool ask, bool writable)
    {
        std::optional<QString> error;
        m_portal.openFile(path, ask, writable, [&](const QString& e) { error = e; });
        return QTest::qWaitFor([&] { return error.has_value(); }) ? *error : QStringLiteral("no answer");
    }

private slots:
    void initTestCase()
    {
        QDBusConnection bus = QDBusConnection::sessionBus();
        // Only on the private bus ctest starts: never take the name on a desktop's own.
        if (!bus.isConnected() || !bus.registerService(QStringLiteral("org.freedesktop.portal.Desktop")))
            QSKIP("needs a session bus without a portal (dbus-run-session)");
        QVERIFY(bus.registerVirtualObject(QStringLiteral("/org/freedesktop/portal/desktop"), &m_fake, QDBusConnection::SubPath));
    }
    void init()
    {
        m_fake.requests.clear();
        m_fake.response = 0;
        m_fake.refuse = false;
        m_fake.hold = false;
        m_fake.paths.clear();
        m_fake.closed.clear();
        m_fake.uris.clear();
    }

    void opensAndShares()
    {
        QTemporaryDir dir;
        const QString path = dir.filePath(QStringLiteral("näme.txt"));
        QFile f(path);
        QVERIFY(f.open(QIODevice::WriteOnly) && f.write("hello") == 5);
        f.close();
        QCOMPARE(open(path, false, true), QString());
        QCOMPARE(m_fake.requests.last().interface, QStringLiteral("org.freedesktop.portal.OpenURI"));
        QCOMPARE(m_fake.requests.last().content, QByteArray("hello"));
        QVERIFY(m_fake.requests.last().canWrite);
        QVERIFY(m_fake.requests.last().options.value(QStringLiteral("writable")).toBool());
        QVERIFY(!m_fake.requests.last().options.value(QStringLiteral("ask")).toBool());
        // Shared: the user picks the app, which can only read.
        QCOMPARE(open(path, true, false), QString());
        QVERIFY(!m_fake.requests.last().canWrite);
        QVERIFY(m_fake.requests.last().options.value(QStringLiteral("ask")).toBool());
        // A write-protected file still opens, to read.
        QVERIFY(QFile::setPermissions(path, QFile::ReadOwner));
        QCOMPARE(open(path, false, true), QString());
        QVERIFY(!m_fake.requests.last().options.value(QStringLiteral("writable")).toBool());
        // Closing the list of apps is no error; a failure and a refusal are.
        m_fake.response = 1;
        QCOMPARE(open(path, true, false), QString());
        m_fake.response = 2;
        QVERIFY(!open(path, true, false).isEmpty());
        m_fake.refuse = true;
        QVERIFY(open(path, true, false).contains(QStringLiteral("not today")));
    }

    // A link put in the file's place after the core checked it is not followed.
    void followsNoLink()
    {
        QTemporaryDir dir;
        QFile f(dir.filePath(QStringLiteral("secret")));
        QVERIFY(f.open(QIODevice::WriteOnly));
        f.close();
        QVERIFY(QFile::link(f.fileName(), dir.filePath(QStringLiteral("link"))));
        QVERIFY(!open(dir.filePath(QStringLiteral("link")), false, true).isEmpty());
        QVERIFY(!open(dir.filePath(QStringLiteral("gone")), false, true).isEmpty());
        QVERIFY(m_fake.requests.isEmpty());
    }

    // Cancelling takes the desktop's dialog down, and a late answer reaches nobody.
    void cancels()
    {
        m_fake.hold = true;
        bool answered = false;
        m_portal.chooseFiles(QStringLiteral("Add files"), [&](const QStringList&, const QString&) { answered = true; });
        QTRY_COMPARE(m_fake.paths.size(), 1);
        m_portal.cancel();
        QTRY_COMPARE(m_fake.closed, m_fake.paths);
        QDBusMessage s = QDBusMessage::createSignal(m_fake.paths.first(), QStringLiteral("org.freedesktop.portal.Request"), QStringLiteral("Response"));
        s << 0u << QVariantMap{{QStringLiteral("uris"), QStringList{QStringLiteral("file:///run/user/1/doc/a")}}};
        QVERIFY(QDBusConnection::sessionBus().send(s));
        QTest::qWait(100);
        QVERIFY(!answered);
    }

    void choosesFiles()
    {
        std::optional<QStringList> paths;
        QString error;
        const auto ask = [&] {
            paths.reset();
            m_portal.chooseFiles(QStringLiteral("Add files"), [&](const QStringList& p, const QString& e) { paths = p; error = e; });
            return QTest::qWaitFor([&] { return paths.has_value(); });
        };
        m_fake.uris = QStringList{QStringLiteral("file:///run/user/1/doc/ab/a%20b.jpg"), QStringLiteral("https://example.com/x")};
        QVERIFY(ask());
        QCOMPARE(m_fake.requests.last().interface, QStringLiteral("org.freedesktop.portal.FileChooser"));
        QVERIFY(m_fake.requests.last().options.value(QStringLiteral("multiple")).toBool());
        QCOMPARE(*paths, QStringList{QStringLiteral("/run/user/1/doc/ab/a b.jpg")});
        QCOMPARE(error, QString());
        m_fake.response = 1; // cancelled
        QVERIFY(ask());
        QVERIFY(paths->isEmpty() && error.isEmpty());
        m_fake.refuse = true;
        QVERIFY(ask());
        QVERIFY(paths->isEmpty() && error.contains(QStringLiteral("not today")));
    }
};

QTEST_GUILESS_MAIN(TestPortal)
#include "tst_portal.moc"
