#include "Autostart.h"
#include "Brand.h"

#include <QDBusConnection>
#include <QDBusMessage>
#include <QDir>
#include <QFile>
#include <QFileInfo>
#include <QRandomGenerator>
#include <QSaveFile>
#include <QSettings>
#include <QStandardPaths>

namespace {
const QString flatpakKey = QStringLiteral("autostart/enabled");

// Quotes an Exec argument as the Desktop Entry spec asks.
QString quoted(QString arg)
{
    for (const char* c : {"\\", "\"", "`", "$"})
        arg.replace(QLatin1String(c), QLatin1Char('\\') + QLatin1String(c));
    return QLatin1Char('"') + arg + QLatin1Char('"');
}
}

Autostart::Autostart(const QString& file, const QString& exec, bool flatpak, QObject* parent)
    : QObject(parent)
    , m_file(file)
    , m_exec(exec)
    , m_flatpak(flatpak)
{
}

QString Autostart::defaultFile()
{
    return QStandardPaths::writableLocation(QStandardPaths::GenericConfigLocation) + QStringLiteral("/autostart/" KY_APP_ID ".desktop");
}

bool Autostart::enabled() const
{
    // The portal's entry is on the host, out of the sandbox's sight: keep its last answer.
    if (m_flatpak)
        return QSettings().value(flatpakKey, false).toBool();
    // A desktop's startup settings switch an entry off without deleting it.
    QFile f(m_file);
    if (!f.open(QIODevice::ReadOnly))
        return false;
    const QString entry = QString::fromUtf8(f.readAll());
    return !entry.contains(QStringLiteral("\nHidden=true")) && !entry.contains(QStringLiteral("\nX-GNOME-Autostart-enabled=false"));
}

void Autostart::refresh()
{
    // The portal is the only judge of the host's entry: asking again with the last answer
    // brings a permission revoked since back to off (no prompt once the user has decided).
    if (m_flatpak && enabled()) {
        m_quiet = true;
        setEnabled(true);
    } else if (!m_flatpak && enabled()) {
        // Only the entry this app wrote itself; one the user edited is theirs.
        QFile f(m_file);
        if (f.open(QIODevice::ReadOnly) && QString::fromUtf8(f.readAll()).contains(QStringLiteral("\nExec=%1\n").arg(quoted(m_exec))))
            setEnabled(true);
    }
}

void Autostart::setEnabled(bool on)
{
    if (m_flatpak) {
        // One request at a time: the latest wish is sent once the open one is answered, so
        // every answer belongs to the request that gets it.
        if (!m_request.isEmpty()) {
            m_next = on;
            return;
        }
        m_asked = on;
        QDBusConnection bus = QDBusConnection::sessionBus();
        const QString token = QStringLiteral("kydrive%1").arg(QRandomGenerator::global()->generate());
        // Subscribe before asking: the answer can arrive before the call returns.
        m_request = QStringLiteral("/org/freedesktop/portal/desktop/request/%1/%2")
                        .arg(bus.baseService().mid(1).replace(QLatin1Char('.'), QLatin1Char('_')), token);
        bus.connect(QStringLiteral("org.freedesktop.portal.Desktop"), m_request, QStringLiteral("org.freedesktop.portal.Request"),
                    QStringLiteral("Response"), this, SLOT(portalResponse(uint, QVariantMap)));
        QDBusMessage msg = QDBusMessage::createMethodCall(QStringLiteral("org.freedesktop.portal.Desktop"), QStringLiteral("/org/freedesktop/portal/desktop"),
                                                          QStringLiteral("org.freedesktop.portal.Background"), QStringLiteral("RequestBackground"));
        msg << QString() << QVariantMap{{QStringLiteral("handle_token"), token},
                                        {QStringLiteral("reason"), tr("Keep your %1 folder in sync after you sign in.").arg(QStringLiteral(KY_BRAND_NAME))},
                                        {QStringLiteral("autostart"), on},
                                        {QStringLiteral("commandline"), QStringList{QStringLiteral("kydrive-desktop"), QStringLiteral("--background")}}};
        if (const QDBusMessage reply = bus.call(msg); reply.type() == QDBusMessage::ErrorMessage) {
            bus.disconnect(QStringLiteral("org.freedesktop.portal.Desktop"), m_request, QStringLiteral("org.freedesktop.portal.Request"),
                           QStringLiteral("Response"), this, SLOT(portalResponse(uint, QVariantMap)));
            m_request.clear();
            m_next.reset();
            m_quiet = false;
            emit failed(tr("Could not change start at login: %1").arg(reply.errorMessage()));
            emit enabledChanged();
        }
        return;
    }
    bool ok = true;
    if (on) {
        QDir().mkpath(QFileInfo(m_file).absolutePath());
        QSaveFile f(m_file);
        ok = f.open(QIODevice::WriteOnly)
            && f.write(QStringLiteral("[Desktop Entry]\nType=Application\nName=%2\nExec=%1 --background\nIcon=" KY_APP_ID "\nNoDisplay=true\nX-GNOME-Autostart-enabled=true\n")
                           .arg(quoted(m_exec), QStringLiteral(KY_BRAND_NAME)).toUtf8()) > 0
            && f.commit();
    } else if (QFileInfo::exists(m_file)) {
        ok = QFile::remove(m_file);
    }
    if (!ok)
        emit failed(tr("Could not change start at login in %1").arg(QFileInfo(m_file).absolutePath()));
    emit enabledChanged();
}

void Autostart::portalResponse(uint response, const QVariantMap& results)
{
    QDBusConnection::sessionBus().disconnect(QStringLiteral("org.freedesktop.portal.Desktop"), m_request, QStringLiteral("org.freedesktop.portal.Request"),
                                             QStringLiteral("Response"), this, SLOT(portalResponse(uint, QVariantMap)));
    m_request.clear();
    if (response == 0)
        QSettings().setValue(flatpakKey, results.value(QStringLiteral("autostart")).toBool());
    else if (m_asked) // refused: it is not on
        QSettings().setValue(flatpakKey, false);
    if (response != 0 && !m_quiet)
        emit failed(tr("Start at login was not changed."));
    m_quiet = false;
    emit enabledChanged();
    if (const std::optional<bool> next = std::exchange(m_next, std::nullopt); next && *next != enabled())
        setEnabled(*next);
}
