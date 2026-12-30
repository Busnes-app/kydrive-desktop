#include "CoreClient.h"
#include "Brand.h"

#include <QDateTime>
#include <QDesktopServices>
#include <QFileInfo>
#include <QJsonArray>
#include <QJsonDocument>
#include <QJsonObject>
#include <QProcess>
#include <QRegularExpression>
#include <QStandardPaths>
#include <QUrl>
#include <QVersionNumber>

#include <csignal>
#include <sys/socket.h>
#include <sys/syscall.h>
#include <unistd.h>

CoreClient::CoreClient(const QString& socketPath, const QString& corePath, QObject* parent)
    : QObject(parent)
    , m_socketPath(socketPath)
    , m_corePath(corePath)
{
    connect(&m_socket, &QLocalSocket::connected, this, [this] {
        emit connectedChanged();
        flush();
    });
    connect(&m_socket, &QLocalSocket::disconnected, this, [this] {
        emit connectedChanged();
        failAll(tr("%1 sync stopped").arg(QStringLiteral(KY_BRAND_NAME)));
    });
    connect(&m_socket, &QLocalSocket::errorOccurred, this, [this](QLocalSocket::LocalSocketError) {
        if (m_socket.state() == QLocalSocket::ConnectedState)
            return;
        // Nothing listening: start the core, at most once a minute, then let the next call retry.
        if (!m_corePath.isEmpty() && (!m_started.isValid() || m_started.hasExpired(60000))) {
            m_started.start();
            QProcess::startDetached(m_corePath, {});
        }
        failAll(tr("%1 sync is not running").arg(QStringLiteral(KY_BRAND_NAME)));
    });
    connect(&m_socket, &QLocalSocket::readyRead, this, &CoreClient::readReplies);
    m_poll.setInterval(3000);
    connect(&m_poll, &QTimer::timeout, this, &CoreClient::refresh);
    m_poll.start();
}

// The socket outlives the other members and reports its disconnect while dying.
CoreClient::~CoreClient()
{
    m_socket.disconnect(this);
}

// The core's own choice (core/cmd/kydrive-sync/main.go): the runtime dir, else the config dir.
// Never a shared temp dir, where another user could answer in the core's place.
QString CoreClient::defaultSocketPath()
{
    QString dir = qEnvironmentVariable("XDG_RUNTIME_DIR");
    if (dir.isEmpty())
        dir = QStandardPaths::writableLocation(QStandardPaths::GenericConfigLocation);
    return dir + QStringLiteral("/" KY_STATE "/sync.sock");
}

QString CoreClient::hostedServer()
{
#if KY_KROTRI
    static const QRegularExpression allowed(QRegularExpression::anchoredPattern(QStringLiteral("([a-z0-9-]+\\.)*krotri\\.app")));
    const QString domain = qEnvironmentVariable("KROTRI_DOMAIN");
    return QStringLiteral("https://drive.") + (allowed.match(domain).hasMatch() ? domain : QStringLiteral("krotri.app"));
#else
    return {};
#endif
}

void CoreClient::call(const QString& method, const QVariantMap& params, Reply done)
{
    const qint64 id = m_nextId++;
    m_pending.insert(id, [this, selection = m_selection, method, done](const QJsonValue& result, const QString& error) {
        if (done && (selection == m_selection || method == QStringLiteral("AddAccount"))) done(result, error);
    });
    QVariantMap scoped = params;
    if (method != QStringLiteral("Accounts") && method != QStringLiteral("AddAccount"))
        scoped.insert(QStringLiteral("AccountID"), m_accountID);
    const QJsonObject req{{QStringLiteral("method"), QStringLiteral("Core.") + method},
                          {QStringLiteral("params"), QJsonArray{QJsonObject::fromVariantMap(scoped)}},
                          {QStringLiteral("id"), id}};
    m_outbox << QJsonDocument(req).toJson(QJsonDocument::Compact) + '\n';
    if (m_socket.state() == QLocalSocket::UnconnectedState)
        m_socket.connectToServer(m_socketPath);
    else
        flush();
}

void CoreClient::flush()
{
    if (m_socket.state() != QLocalSocket::ConnectedState)
        return;
    for (const QByteArray& line : std::as_const(m_outbox))
        m_socket.write(line);
    m_outbox.clear();
}

void CoreClient::readReplies()
{
    while (m_socket.canReadLine()) {
        const QJsonObject reply = QJsonDocument::fromJson(m_socket.readLine()).object();
        Reply done = m_pending.take(reply[QStringLiteral("id")].toInteger());
        const QJsonValue err = reply[QStringLiteral("error")];
        if (done)
            done(reply[QStringLiteral("result")], err.isNull() ? QString() : err.toString());
    }
}

void CoreClient::failAll(const QString& error)
{
    m_outbox.clear();
    const auto pending = std::exchange(m_pending, {});
    for (const Reply& done : pending)
        if (done)
            done(QJsonValue(), error);
}

void CoreClient::setError(const QString& error)
{
    if (error != m_error) {
        m_error = error;
        emit errorChanged();
    }
}

void CoreClient::setFarewell(const QString& message)
{
    if (message != m_farewell) {
        m_farewell = message;
        emit errorChanged();
    }
}

void CoreClient::clearNotices()
{
    m_notices.clear();
    emit noticesChanged();
}

CoreClient::Reply CoreClient::reportErrors(Reply done)
{
    return [this, done](const QJsonValue& result, const QString& error) {
        setError(error);
        if (done && error.isEmpty())
            done(result, error);
        refresh();
    };
}

void CoreClient::refresh()
{
    call(QStringLiteral("Accounts"), {}, [this](const QJsonValue& result, const QString& error) {
        if (!error.isEmpty()) return;
        m_accounts = result.toArray().toVariantList();
        emit accountsChanged();
        if (!m_linking) {
            bool found = false;
            for (const auto& entry : m_accounts) {
                const QVariantMap account = entry.toMap();
                if (account.value(QStringLiteral("ID")).toString() != m_accountID)
                    continue;
                found = true;
                const QString owner = account.value(QStringLiteral("Server")).toString() + QLatin1Char('\n') + account.value(QStringLiteral("User")).toString()
                    + QLatin1Char('\n') + account.value(QStringLiteral("OrgID")).toString();
                if (const QString before = std::exchange(m_owner, owner); !before.isEmpty() && before != owner) {
                    selectAccount(m_accountID);
                    return;
                }
            }
            if (!found) {
                const QString next = m_accounts.isEmpty() ? QString() : m_accounts.first().toMap().value(QStringLiteral("ID")).toString();
                const QString farewell = std::exchange(m_unlinking, {});
                if (next != m_accountID) selectAccount(next);
                if (!farewell.isEmpty()) setFarewell(farewell);
            } else {
                m_unlinking.clear();
            }
        }
    });
    call(QStringLiteral("Status"), {}, [this](const QJsonValue& result, const QString& error) {
        if (!error.isEmpty())
            return setError(error);
        // The core answers again: a lost-connection error no longer holds.
        if (m_error == tr("%1 sync stopped").arg(QStringLiteral(KY_BRAND_NAME)) || m_error == tr("%1 sync is not running").arg(QStringLiteral(KY_BRAND_NAME)))
            setError(QString());
        m_status = result.toObject().toVariantMap();
        replaceIfOlder();
        emit statusChanged();
    });
    call(QStringLiteral("Conflicts"), {}, [this](const QJsonValue& result, const QString& error) {
        if (error.isEmpty()) {
            m_conflicts = result.toArray().toVariantList();
            emit conflictsChanged();
        }
    });
    call(QStringLiteral("Activity"), {{QStringLiteral("After"), qMax<qint64>(m_lastActivity, 0)}},
         [this](const QJsonValue& result, const QString& error) {
             if (!error.isEmpty())
                 return;
             const bool baseline = m_lastActivity < 0;
             const QJsonArray entries = result.toArray();
             // Newest first; announce oldest first.
             for (qsizetype i = entries.size() - 1; i >= 0; --i) {
                 const QJsonObject a = entries[i].toObject();
                 const qint64 id = a[QStringLiteral("ID")].toInteger();
                 if (id <= m_lastActivity)
                     continue;
                 const qint64 created = a[QStringLiteral("Created")].toInteger();
                 if (a[QStringLiteral("Level")].toString() == QStringLiteral("warn")) {
                     // Announced before this window started, perhaps, and not read yet.
                     if (!baseline || created > QDateTime::currentSecsSinceEpoch() - 24 * 60 * 60) {
                         m_notices.prepend(QVariantMap{{QStringLiteral("Message"), a[QStringLiteral("Message")].toString()}, {QStringLiteral("Created"), created}});
                         m_notices.resize(qMin<qsizetype>(m_notices.size(), 5));
                         emit noticesChanged();
                     }
                     if (!baseline)
                         emit warning(a[QStringLiteral("Message")].toString().toHtmlEscaped());
                 }
                 m_lastActivity = id;
             }
             m_lastActivity = qMax<qint64>(m_lastActivity, 0);
         });
}

// A core older than this shell (still running from before an upgrade) is asked to quit, at most
// once a minute; it refuses while it syncs. The next call then finds none and starts this
// shell's own core. A core without a version cannot quit. If the same older version answers
// again, that is the core installed at corePath (the shell was upgraded alone): it is kept.
void CoreClient::replaceIfOlder()
{
    const QString version = m_status.value(QStringLiteral("Version")).toString();
    if (version.isEmpty() && !m_corePath.isEmpty())
        return endUnversioned();
    if (m_error == olderRunning())
        setError(QString());
    const QVersionNumber running = QVersionNumber::fromString(version);
    if (m_corePath.isEmpty() || running.isNull() || running >= QVersionNumber::fromString(QStringLiteral(KYDRIVE_VERSION))
        || version == m_quitVersion || (m_quitAsked.isValid() && !m_quitAsked.hasExpired(m_quitCooldownMs)))
        return;
    m_quitAsked.start();
    call(QStringLiteral("Quit"), {}, [this, version](const QJsonValue&, const QString& error) {
        if (error.isEmpty())
            m_quitVersion = version;
    });
}

// Q8: the released 0.6.0 core reports no version and has no Quit. While it is idle it is sent
// SIGTERM, once, after checking the socket's peer is this user's core; the next call
// then starts this shell's core. A peer that cannot be seen (the Flatpak's own PID namespace),
// or an unversioned core still answering a minute later, leaves a notice instead.
void CoreClient::endUnversioned()
{
    if (m_status.value(QStringLiteral("State")).toString() == QStringLiteral("syncing")
        || (m_quitAsked.isValid() && !m_quitAsked.hasExpired(m_quitCooldownMs)))
        return;
    if (!m_unversionedEnded) {
        ucred peer{};
        socklen_t len = sizeof peer;
        if (getsockopt(int(m_socket.socketDescriptor()), SOL_SOCKET, SO_PEERCRED, &peer, &len) == 0 && peer.pid > 0 && peer.uid == getuid()) {
            // The pidfd pins the process: the one checked is the one signalled.
            const int pidfd = int(syscall(SYS_pidfd_open, peer.pid, 0));
            char exe[4096];
            const ssize_t n = pidfd < 0 ? -1 : readlink(QStringLiteral("/proc/%1/exe").arg(peer.pid).toLocal8Bit().constData(), exe, sizeof exe - 1);
            // An upgraded package leaves "/usr/bin/kydrive-sync (deleted)".
            const QString name = n > 0 ? QFileInfo(QString::fromLocal8Bit(exe, n)).fileName() : QString();
            const bool ended = (name == QStringLiteral(KY_CORE) || name == QStringLiteral(KY_CORE " (deleted)"))
                && syscall(SYS_pidfd_send_signal, pidfd, SIGTERM, nullptr, 0) == 0;
            if (pidfd >= 0)
                close(pidfd);
            if (ended) {
                m_unversionedEnded = true;
                m_quitAsked.start();
                return;
            }
        }
    }
    setError(olderRunning());
}

QString CoreClient::olderRunning()
{
    return tr("An older %1 is still running. Log out and back in to finish the upgrade.").arg(QStringLiteral(KY_BRAND_NAME));
}

void CoreClient::loadWorkspaces()
{
    call(QStringLiteral("Workspaces"), {}, reportErrors([this](const QJsonValue& result, const QString&) {
             m_workspaces = result.toArray().toVariantList();
             emit workspacesChanged();
         }));
}

QString CoreClient::asciiAddress(const QString& typed)
{
    const QString trimmed = typed.trimmed();
    const QUrl url(trimmed.contains(QLatin1String("://")) ? trimmed : QStringLiteral("https://") + trimmed);
    return url.isValid() && !url.host().isEmpty() ? url.toString(QUrl::FullyEncoded) : trimmed;
}

static QVariantMap linkParams(const QString& server, const QString& name, bool selfHosted)
{
    return {{QStringLiteral("Server"), selfHosted ? CoreClient::asciiAddress(server) : server}, {QStringLiteral("Name"), name}, {QStringLiteral("SelfHosted"), selfHosted}};
}

void CoreClient::link(const QString& server, const QString& name, bool selfHosted)
{
    waitForBrowser(QStringLiteral("Link"), linkParams(server, name, selfHosted));
}

void CoreClient::signIn()
{
    waitForBrowser(QStringLiteral("SignIn"), {});
}

// Link and SignIn return once the user approves in the browser, after the core's ten-minute
// timeout, or on CancelLink.
void CoreClient::waitForBrowser(const QString& method, const QVariantMap& params)
{
    m_linking = true;
    setFarewell({});
    emit linkingChanged();
    call(method, params, [this, method](const QJsonValue& result, const QString& error) {
        setError(error);
        m_linking = false;
        emit linkingChanged();
        if (error.isEmpty() && method == QStringLiteral("AddAccount")) {
            selectAccount(result.toObject().value(QStringLiteral("ID")).toString());
            return;
        }
        if (error.isEmpty())
            loadWorkspaces();
        refresh();
    });
}

void CoreClient::cancelLink()
{
    call(QStringLiteral("CancelLink"), {});
}

void CoreClient::unlink(bool removeFiles)
{
    call(QStringLiteral("RemoveAccount"), {{QStringLiteral("RemoveFiles"), removeFiles}}, [this](const QJsonValue&, const QString& error) {
        // The account can be gone and the core still have something to say: the server or the
        // keyring did not follow. That outlives the account.
        m_unlinking = error;
        setError(error);
        if (error.isEmpty())
            selectAccount(QString());
        refresh();
    });
}

void CoreClient::choose(const QStringList& ids)
{
    call(QStringLiteral("Choose"), {{QStringLiteral("IDs"), ids}}, reportErrors([this](const QJsonValue&, const QString&) { loadWorkspaces(); }));
}

void CoreClient::pause(bool paused)
{
    call(QStringLiteral("Pause"), {{QStringLiteral("Paused"), paused}}, reportErrors());
}

// question is the one that was shown (HeldQuestion): the core refuses to delete for an older one.
void CoreClient::confirmDeletes(const QString& workspace, const QString& question, bool allow)
{
    call(QStringLiteral("ConfirmDeletes"), {{QStringLiteral("Workspace"), workspace}, {QStringLiteral("Question"), question}, {QStringLiteral("Allow"), allow}}, reportErrors());
}

// Ends the wait of a file removal for a folder that is not there (FilesWait).
void CoreClient::keepFiles()
{
    call(QStringLiteral("KeepFiles"), {}, reportErrors());
}

void CoreClient::openFolder()
{
    QDesktopServices::openUrl(QUrl::fromLocalFile(m_status.value(QStringLiteral("Root")).toString()));
}

void CoreClient::openInBrowser()
{
    const QUrl url(m_status.value(QStringLiteral("Server")).toString());
    if (url.scheme() == QStringLiteral("https") || url.scheme() == QStringLiteral("http"))
        QDesktopServices::openUrl(url);
}

void CoreClient::selectAccount(const QString& id)
{
    if (m_linking) return;
    ++m_selection;
    m_accountID = id;
    m_owner.clear();
    m_workspaces.clear(); m_conflicts.clear(); m_status.clear(); m_notices.clear();
    setFarewell({});
    m_lastActivity = -1;
    setError({});
    emit accountChanged();
    emit workspacesChanged(); emit conflictsChanged(); emit noticesChanged(); emit statusChanged(); emit accountsChanged();
    refresh();
    if (!id.isEmpty()) loadWorkspaces();
}

void CoreClient::addAccount(const QString& server, const QString& name, bool selfHosted)
{
    waitForBrowser(QStringLiteral("AddAccount"), linkParams(server, name, selfHosted));
}
