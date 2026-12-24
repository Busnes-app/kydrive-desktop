#pragma once

#include <QElapsedTimer>
#include <QHash>
#include <QJsonValue>
#include <QLocalSocket>
#include <QObject>
#include <QTimer>
#include <QVariantList>
#include <QVariantMap>

#include <functional>

// The shell's only link to kydrive-sync: JSON-RPC 1.0 ("Core.<Method>") over the core's
// owner-only Unix socket. It holds no sync logic; it renders what the core reports.
class CoreClient : public QObject
{
    Q_OBJECT
    Q_PROPERTY(QVariantList accounts READ accounts NOTIFY accountsChanged)
    Q_PROPERTY(QString accountID READ accountID NOTIFY accountChanged)
    Q_PROPERTY(QVariantMap status READ status NOTIFY statusChanged)
    Q_PROPERTY(QVariantList workspaces READ workspaces NOTIFY workspacesChanged)
    Q_PROPERTY(QVariantList conflicts READ conflicts NOTIFY conflictsChanged)
    Q_PROPERTY(QVariantList notices READ notices NOTIFY noticesChanged)
    Q_PROPERTY(bool connected READ connected NOTIFY connectedChanged)
    Q_PROPERTY(bool linking READ linking NOTIFY linkingChanged)
    Q_PROPERTY(QString error READ error NOTIFY errorChanged)
    Q_PROPERTY(QString hostedServer READ hostedServer CONSTANT)

public:
    using Reply = std::function<void(const QJsonValue& result, const QString& error)>;

    // corePath, when set, is started (at most once a minute) if nothing answers on socketPath.
    explicit CoreClient(const QString& socketPath, const QString& corePath, QObject* parent = nullptr);
    ~CoreClient() override;

    static QString defaultSocketPath();

    // A typed address with its server name in ASCII (an international name as xn--…), the form
    // the core checks. Anything that is no address is returned as it is, for the core to refuse.
    static QString asciiAddress(const QString& typed);

    // The Krotri build's Drive server; empty in the Ky build, which asks for an address.
    // KROTRI_DOMAIN moves it within krotri.app for tests (staging.krotri.app); anything else
    // is ignored, so it cannot send a sign-in elsewhere.
    static QString hostedServer();

    QVariantList accounts() const { return m_accounts; }
    QString accountID() const { return m_accountID; }
    Q_INVOKABLE void selectAccount(const QString& id);
    // selfHosted: the server was typed into the form for someone's own server, where the core
    // refuses Krotri's names.
    Q_INVOKABLE void addAccount(const QString& server, const QString& name, bool selfHosted = false);
    QVariantMap status() const { return m_status; }
    QVariantList workspaces() const { return m_workspaces; }
    QVariantList conflicts() const { return m_conflicts; }
    bool connected() const { return m_socket.state() == QLocalSocket::ConnectedState; }
    bool linking() const { return m_linking; }
    QString error() const { return m_farewell.isEmpty() ? m_error : m_farewell; }
    // The core's latest warnings (Message as plain text, Created), newest first: a notification
    // only says that there is one.
    QVariantList notices() const { return m_notices; }
    Q_INVOKABLE void clearNotices();

    void call(const QString& method, const QVariantMap& params, Reply done = {});
    void setQuitCooldownMs(qint64 ms) { m_quitCooldownMs = ms; }

    Q_INVOKABLE void refresh();
    Q_INVOKABLE void loadWorkspaces();
    Q_INVOKABLE void link(const QString& server, const QString& name, bool selfHosted = false);
    Q_INVOKABLE void clearError() { setFarewell({}); setError({}); }
    Q_INVOKABLE void signIn();
    Q_INVOKABLE void cancelLink();
    Q_INVOKABLE void unlink(bool removeFiles);
    Q_INVOKABLE void choose(const QStringList& ids);
    Q_INVOKABLE void pause(bool paused);
    Q_INVOKABLE void confirmDeletes(const QString& workspace, const QString& question, bool allow);
    Q_INVOKABLE void keepFiles();
    Q_INVOKABLE void openFolder();
    Q_INVOKABLE void openInBrowser();

signals:
    void accountsChanged();
    void accountChanged(); // another account is selected, or another person's has its place
    void statusChanged();
    void workspacesChanged();
    void conflictsChanged();
    void noticesChanged();
    void connectedChanged();
    void linkingChanged();
    void errorChanged();
    void warning(const QString& message); // HTML-escaped, for notification bodies

private:
    void flush();
    void readReplies();
    void failAll(const QString& error);
    void setError(const QString& error);
    void setFarewell(const QString& message);
    Reply reportErrors(Reply done = {});
    void replaceIfOlder();
    void endUnversioned();
    static QString olderRunning();
    void waitForBrowser(const QString& method, const QVariantMap& params);

    QString m_socketPath;
    QString m_corePath;
    QLocalSocket m_socket;
    QTimer m_poll;
    QList<QByteArray> m_outbox;
    QHash<qint64, Reply> m_pending;
    qint64 m_nextId = 1;
    qint64 m_lastActivity = -1;
    QElapsedTimer m_started; // when the core was last started here
    QElapsedTimer m_quitAsked; // when an older core was last asked to quit
    qint64 m_quitCooldownMs = 60000;
    QString m_quitVersion; // the version it reported: one that comes back is the installed core
    bool m_unversionedEnded = false; // an unversioned (0.6.0) core was sent SIGTERM
    bool m_linking = false;
    QVariantList m_accounts;
    QString m_accountID;
    QString m_owner; // whose account m_accountID is; the first one's ID outlives it
    int m_selection = 0; // counts selections, so a late answer for an earlier one is dropped
    QVariantMap m_status;
    QVariantList m_workspaces;
    QVariantList m_conflicts;
    QVariantList m_notices;
    QString m_error;
    QString m_unlinking; // what the core said of an unlink, until the account is seen to be gone
    QString m_farewell; // the same afterwards: the next account's calls do not replace it
};
