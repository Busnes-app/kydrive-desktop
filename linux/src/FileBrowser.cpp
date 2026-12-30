#include "FileBrowser.h"
#include "CoreClient.h"
#include "Portal.h"

#include <QJsonArray>
#include <QJsonObject>

namespace {
QVariantMap item(const QVariantMap& entry)
{
    return {{QStringLiteral("Path"), entry.value(QStringLiteral("Path"))}, {QStringLiteral("Item"), entry.value(QStringLiteral("ID"))}};
}
}

FileBrowser::FileBrowser(CoreClient* core, Portal* portal, QObject* parent)
    : QObject(parent)
    , m_core(core)
    , m_portal(portal)
{
    // Another account: neither its folder nor the desktop's dialogs about its files stay.
    connect(m_core, &CoreClient::accountChanged, this, [this] {
        m_portal->cancel();
        close();
    });
    // Every pass may have changed the folder or what is uploaded; a failed listing is tried again.
    connect(m_core, &CoreClient::statusChanged, this, [this] {
        const QVariantMap s = m_core->status();
        const QString pass = s.value(QStringLiteral("State")).toString() + QLatin1Char(' ') + s.value(QStringLiteral("LastSync")).toString();
        if ((pass != std::exchange(m_pass, pass) || !m_error.isEmpty()) && !m_workspace.isEmpty())
            reload();
    });
}

void FileBrowser::open(const QString& workspace, const QString& path)
{
    ++m_folder;
    m_workspace = workspace;
    m_path = path;
    m_entries.clear();
    m_readOnly = false;
    m_loading = !workspace.isEmpty();
    m_error.clear();
    m_notice.clear();
    m_busy = 0;
    emit folderChanged();
    emit entriesChanged();
    emit stateChanged();
    reload();
}

void FileBrowser::close()
{
    open({});
}

void FileBrowser::reload()
{
    if (m_workspace.isEmpty())
        return;
    m_core->call(QStringLiteral("Files"), {{QStringLiteral("Workspace"), m_workspace}, {QStringLiteral("Path"), m_path}},
                 [this, folder = m_folder](const QJsonValue& result, const QString& error) {
                     if (folder != m_folder)
                         return;
                     m_loading = false;
                     m_error = error;
                     const QVariantList entries = result[QStringLiteral("Entries")].toArray().toVariantList();
                     const bool readOnly = result[QStringLiteral("ReadOnly")].toBool();
                     // An error leaves no list: the workspace may no longer be this account's.
                     if (entries != m_entries || readOnly != m_readOnly) {
                         m_entries = entries;
                         m_readOnly = readOnly;
                         emit entriesChanged();
                     }
                     emit stateChanged();
                 });
}

void FileBrowser::setNotice(const QString& notice)
{
    if (notice != m_notice) {
        m_notice = notice;
        emit stateChanged();
    }
}

void FileBrowser::change(const QString& method, const QVariantMap& params)
{
    QVariantMap in = params;
    in.insert(QStringLiteral("Workspace"), m_workspace);
    ++m_busy;
    emit stateChanged();
    m_core->call(method, in, [this, folder = m_folder](const QJsonValue&, const QString& error) {
        if (folder != m_folder)
            return;
        --m_busy;
        if (!error.isEmpty())
            m_notice = error;
        emit stateChanged();
        reload();
    });
}

void FileBrowser::move(const QVariantMap& entry, const QString& to)
{
    setNotice({});
    QVariantMap in = item(entry);
    in.insert(QStringLiteral("To"), to);
    change(QStringLiteral("MoveFile"), in);
}

void FileBrowser::remove(const QVariantMap& entry)
{
    setNotice({});
    change(QStringLiteral("DeleteFile"), item(entry));
}

void FileBrowser::add()
{
    setNotice({});
    m_portal->chooseFiles(tr("Add files"), [this, folder = m_folder](const QStringList& paths, const QString& error) {
        if (folder != m_folder)
            return; // the user went elsewhere: nothing lands in a folder they did not choose
        setNotice(error);
        for (const QString& p : paths)
            change(QStringLiteral("AddFile"), {{QStringLiteral("Path"), m_path}, {QStringLiteral("Source"), p}});
    });
}

void FileBrowser::show(const QVariantMap& entry, bool ask)
{
    setNotice({});
    QVariantMap in = item(entry);
    in.insert(QStringLiteral("Workspace"), m_workspace);
    m_core->call(QStringLiteral("FilePath"), in,
                 [this, ask, folder = m_folder](const QJsonValue& result, const QString& error) {
                     if (folder != m_folder)
                         return;
                     if (!error.isEmpty())
                         return setNotice(error);
                     // A shared file is handed over to read; an opened one may be edited and saved.
                     // Whether it may be edited is the core's answer of now, not the list's of some time
                     // ago; without a clear one it is read only.
                     m_portal->openFile(result[QStringLiteral("Path")].toString(), ask, !ask && result[QStringLiteral("Writable")].toBool(false), [this, folder](const QString& failed) {
                         if (folder == m_folder && !failed.isEmpty())
                             setNotice(failed);
                     });
                 });
}
