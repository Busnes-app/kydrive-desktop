#include "Portal.h"

#include <QDBusConnection>
#include <QDBusMessage>
#include <QDBusPendingCallWatcher>
#include <QDBusPendingReply>
#include <QRandomGenerator>
#include <QUrl>

#include <fcntl.h>
#include <unistd.h>

namespace {
const QString kService = QStringLiteral("org.freedesktop.portal.Desktop");
const QString kPath = QStringLiteral("/org/freedesktop/portal/desktop");
}

// interface is the part after org.freedesktop.portal.; both portals used here name their method
// OpenFile and take the options last.
PortalRequest::PortalRequest(const QString& interface, const QVariantList& arguments, QVariantMap options, Done done, QObject* parent)
    : QObject(parent)
    , m_done(std::move(done))
{
    QDBusConnection bus = QDBusConnection::sessionBus();
    const QString token = QStringLiteral("kydrive%1").arg(QRandomGenerator::global()->generate());
    // Subscribe before asking: the answer can arrive before the call returns.
    m_path = QStringLiteral("/org/freedesktop/portal/desktop/request/%1/%2").arg(bus.baseService().mid(1).replace(QLatin1Char('.'), QLatin1Char('_')), token);
    bus.connect(kService, m_path,
                QStringLiteral("org.freedesktop.portal.Request"), QStringLiteral("Response"), this, SLOT(response(uint, QVariantMap)));
    options.insert(QStringLiteral("handle_token"), token);
    QDBusMessage msg = QDBusMessage::createMethodCall(kService, kPath, QStringLiteral("org.freedesktop.portal.") + interface, QStringLiteral("OpenFile"));
    msg.setArguments(QVariantList(arguments) << options);
    auto* watcher = new QDBusPendingCallWatcher(bus.asyncCall(msg), this);
    connect(watcher, &QDBusPendingCallWatcher::finished, this, [this](QDBusPendingCallWatcher* w) {
        if (w->isError())
            finish(2, {}, w->error().message());
    });
}

void PortalRequest::response(uint response, const QVariantMap& results)
{
    finish(response, results, {});
}

void PortalRequest::finish(uint response, const QVariantMap& results, const QString& error)
{
    if (const Done done = std::exchange(m_done, nullptr)) {
        done(response, results, error);
        deleteLater();
    }
}

void PortalRequest::cancel()
{
    m_done = nullptr;
    QDBusConnection::sessionBus().send(QDBusMessage::createMethodCall(kService, m_path, QStringLiteral("org.freedesktop.portal.Request"), QStringLiteral("Close")));
    deleteLater();
}

void Portal::cancel()
{
    for (PortalRequest* request : findChildren<PortalRequest*>(Qt::FindDirectChildrenOnly))
        request->cancel();
}

void Portal::openFile(const QString& path, bool ask, bool writable, std::function<void(const QString&)> done)
{
    // The core checked the path; a link put there since is not followed. A pipe never blocks.
    const QByteArray name = path.toLocal8Bit();
    const int flags = O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC;
    int fd = writable ? open(name.constData(), O_RDWR | flags) : -1;
    if (fd < 0) { // a write-protected file still opens to read
        writable = false;
        fd = open(name.constData(), O_RDONLY | flags);
    }
    if (fd < 0)
        return done(tr("The file could not be opened."));
    const QDBusUnixFileDescriptor handle(fd); // its own copy
    close(fd);
    new PortalRequest(QStringLiteral("OpenURI"), {QString(), QVariant::fromValue(handle)},
                      {{QStringLiteral("ask"), ask}, {QStringLiteral("writable"), writable}},
                      [done](uint response, const QVariantMap&, const QString& error) {
                          // 1 is the user closing the list of apps.
                          done(!error.isEmpty() ? tr("Could not ask the desktop to open the file: %1").arg(error)
                               : response > 1 ? tr("No app opened the file.") : QString());
                      }, this);
}

void Portal::chooseFiles(const QString& title, std::function<void(const QStringList&, const QString&)> done)
{
    new PortalRequest(QStringLiteral("FileChooser"), {QString(), title}, {{QStringLiteral("multiple"), true}},
                      [done](uint response, const QVariantMap& results, const QString& error) {
                          QStringList paths;
                          if (response == 0)
                              for (const QString& uri : results.value(QStringLiteral("uris")).toStringList())
                                  if (const QUrl url(uri); url.isLocalFile())
                                      paths << url.toLocalFile();
                          done(paths, !error.isEmpty() ? tr("Could not ask the desktop for a file: %1").arg(error)
                               : response > 1 || (response == 0 && paths.isEmpty()) ? tr("No file was chosen.") : QString());
                      }, this);
}
