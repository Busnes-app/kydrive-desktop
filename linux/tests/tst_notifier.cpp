#include "Notifier.h"

#include <QDBusConnection>
#include <QDBusMessage>
#include <QDBusVirtualObject>
#include <QTest>

// The desktop's notification server: it records what is shown and closed.
class FakeServer : public QDBusVirtualObject
{
public:
    QStringList bodies;
    QList<uint> closed;

    QString introspect(const QString&) const override { return {}; }
    bool handleMessage(const QDBusMessage& m, const QDBusConnection& bus) override
    {
        if (m.member() == QLatin1String("Notify")) {
            bodies << m.arguments().value(4).toString();
            return bus.send(m.createReply(uint(bodies.size())));
        }
        if (m.member() == QLatin1String("CloseNotification")) {
            closed << m.arguments().value(0).toUInt();
            return bus.send(m.createReply());
        }
        return false;
    }
};

class TestNotifier : public QObject
{
    Q_OBJECT
    FakeServer m_fake;

private slots:
    void initTestCase()
    {
        QDBusConnection bus = QDBusConnection::sessionBus();
        // Only on the private bus ctest starts: never take the name on a desktop's own.
        if (!bus.isConnected() || !bus.registerService(QStringLiteral("org.freedesktop.Notifications")))
            QSKIP("needs a session bus without a notification server (dbus-run-session)");
        QVERIFY(bus.registerVirtualObject(QStringLiteral("/org/freedesktop/Notifications"), &m_fake));
    }

    // Clearing closes what is shown, and what the server has yet to answer for, once.
    void clears()
    {
        Notifier notifier;
        notifier.show(QStringLiteral("KyDrive"), QStringLiteral("one"));
        QTRY_COMPARE(m_fake.bodies, QStringList{QStringLiteral("one")});
        QTest::qWait(50); // the reply
        notifier.show(QStringLiteral("KyDrive"), QStringLiteral("late"));
        notifier.clear();
        QTRY_COMPARE(m_fake.closed, (QList<uint>{1, 2}));
        notifier.show(QStringLiteral("KyDrive"), QStringLiteral("next"));
        QTRY_COMPARE(m_fake.bodies.size(), 3);
        QTest::qWait(50);
        QCOMPARE(m_fake.closed.size(), 2);
        notifier.clear();
        QTRY_COMPARE(m_fake.closed.last(), 3u);
    }
};

QTEST_GUILESS_MAIN(TestNotifier)
#include "tst_notifier.moc"
