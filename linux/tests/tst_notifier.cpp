#include "Brand.h"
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
    QList<uint> replaces;
    QList<uint> closed;

    QString introspect(const QString&) const override { return {}; }
    bool handleMessage(const QDBusMessage& m, const QDBusConnection& bus) override
    {
        if (m.member() == QLatin1String("Notify")) {
            bodies << m.arguments().value(3).toString() + QLatin1Char('|') + m.arguments().value(4).toString();
            const uint old = m.arguments().value(1).toUInt();
            replaces << old;
            return bus.send(m.createReply(old ? old : ++m_last));
        }
        if (m.member() == QLatin1String("CloseNotification")) {
            closed << m.arguments().value(0).toUInt();
            return bus.send(m.createReply());
        }
        return false;
    }

private:
    uint m_last = 0;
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

    // A locked screen may show it: the text is fixed, and later warnings replace the first.
    void saysNothingPrivate()
    {
        Notifier notifier;
        notifier.attention();
        notifier.attention(); // the first is on its way
        QTRY_COMPARE(m_fake.bodies.size(), 1);
        QTest::qWait(50);
        notifier.attention();
        QTRY_COMPARE(m_fake.bodies.size(), 2);
        const QString text = QStringLiteral(KY_BRAND_NAME "|Something needs your attention. Open " KY_BRAND_NAME " to read it.");
        QCOMPARE(m_fake.bodies, (QStringList{text, text}));
        QCOMPARE(m_fake.replaces, (QList<uint>{0, 1}));
        QTest::qWait(50);
        notifier.clear();
        QTRY_COMPARE(m_fake.closed, QList<uint>{1});
    }

    // Clearing closes what is shown, and what the server has yet to answer for, once.
    void clears()
    {
        Notifier notifier;
        m_fake.bodies.clear();
        m_fake.closed.clear();
        notifier.attention();
        QTRY_COMPARE(m_fake.bodies.size(), 1);
        QTest::qWait(50); // the reply
        notifier.clear();
        QTRY_COMPARE(m_fake.closed, QList<uint>{2});
        notifier.attention(); // still on its way when it is taken back
        notifier.clear();
        notifier.attention(); // and this one is for the next account
        QTRY_COMPARE(m_fake.closed, (QList<uint>{2, 3}));
        QTRY_COMPARE(m_fake.bodies.size(), 3);
        QTest::qWait(50);
        QCOMPARE(m_fake.closed.size(), 2);
        notifier.clear();
        QTRY_COMPARE(m_fake.closed, (QList<uint>{2, 3, 4}));
    }
};

QTEST_GUILESS_MAIN(TestNotifier)
#include "tst_notifier.moc"
