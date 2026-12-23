#include "Notifier.h"
#include "Brand.h"

#include <QDBusConnection>
#include <QDBusMessage>
#include <QDBusPendingCallWatcher>
#include <QDBusPendingReply>
#include <QVariantMap>

#include <utility>

static QDBusMessage call(const QString& method, const QVariantList& arguments)
{
    QDBusMessage m = QDBusMessage::createMethodCall(QStringLiteral("org.freedesktop.Notifications"), QStringLiteral("/org/freedesktop/Notifications"),
                                                    QStringLiteral("org.freedesktop.Notifications"), method);
    m.setArguments(arguments);
    return m;
}

static void close(uint id)
{
    QDBusConnection::sessionBus().send(call(QStringLiteral("CloseNotification"), {id}));
}

void Notifier::attention()
{
    if (m_asked == m_cleared)
        return; // the one on its way says it already
    m_asked = m_cleared;
    const QString title = QStringLiteral(KY_BRAND_NAME);
    const QString body = tr("Something needs your attention. Open %1 to read it.").arg(title);
    const QVariantMap hints{{QStringLiteral("desktop-entry"), QStringLiteral(KY_APP_ID)}};
    auto* watcher = new QDBusPendingCallWatcher(
        QDBusConnection::sessionBus().asyncCall(call(QStringLiteral("Notify"), {title, m_shown, QStringLiteral("dialog-warning"), title, body, QStringList(), hints, -1})), this);
    connect(watcher, &QDBusPendingCallWatcher::finished, this, [this, cleared = m_cleared](QDBusPendingCallWatcher* w) {
        w->deleteLater();
        if (m_asked == cleared)
            m_asked = -1;
        const QDBusPendingReply<uint> reply = *w;
        if (reply.isError())
            return;
        if (cleared != m_cleared)
            return close(reply.value());
        m_shown = reply.value();
    });
}

void Notifier::clear()
{
    ++m_cleared;
    if (const uint id = std::exchange(m_shown, 0))
        close(id);
}
