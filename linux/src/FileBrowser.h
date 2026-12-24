#pragma once

#include <QObject>
#include <QVariantList>

class CoreClient;
class Portal;

// The file browser's folder: what the core lists of one folder of the selected account's
// workspaces, and what the user does there. The core changes files; the portal opens them.
class FileBrowser : public QObject
{
    Q_OBJECT
    Q_PROPERTY(QString workspace READ workspace NOTIFY folderChanged)
    Q_PROPERTY(QString path READ path NOTIFY folderChanged) // in the workspace; empty at its top
    Q_PROPERTY(QVariantList entries READ entries NOTIFY entriesChanged)
    Q_PROPERTY(bool readOnly READ readOnly NOTIFY entriesChanged)
    Q_PROPERTY(bool loading READ loading NOTIFY stateChanged) // no answer for this folder yet
    Q_PROPERTY(bool busy READ busy NOTIFY stateChanged) // a change is under way
    Q_PROPERTY(QString error READ error NOTIFY stateChanged) // why the folder is not listed
    Q_PROPERTY(QString notice READ notice NOTIFY stateChanged) // why the last action failed

public:
    FileBrowser(CoreClient* core, Portal* portal, QObject* parent = nullptr);

    QString workspace() const { return m_workspace; }
    QString path() const { return m_path; }
    QVariantList entries() const { return m_entries; }
    bool readOnly() const { return m_readOnly; }
    bool loading() const { return m_loading; }
    bool busy() const { return m_busy > 0; }
    QString error() const { return m_error; }
    QString notice() const { return m_notice; }

    Q_INVOKABLE void open(const QString& workspace, const QString& path = {});
    Q_INVOKABLE void close(); // stops following the folder
    Q_INVOKABLE void reload();
    Q_INVOKABLE void clearNotice() { setNotice({}); }
    // entry is one of entries, whole: its ID goes with it, so that nothing happens to another item
    // that has its path by now.
    Q_INVOKABLE void move(const QVariantMap& entry, const QString& to);
    Q_INVOKABLE void remove(const QVariantMap& entry);
    Q_INVOKABLE void add();
    Q_INVOKABLE void openFile(const QVariantMap& entry) { show(entry, false); }
    Q_INVOKABLE void share(const QVariantMap& entry) { show(entry, true); }

signals:
    void folderChanged();
    void entriesChanged();
    void stateChanged();

private:
    void show(const QVariantMap& entry, bool ask);
    void change(const QString& method, const QVariantMap& params);
    void setNotice(const QString& notice);

    CoreClient* m_core;
    Portal* m_portal;
    QString m_workspace, m_path, m_error, m_notice;
    QVariantList m_entries;
    bool m_readOnly = false;
    bool m_loading = false;
    int m_busy = 0;
    int m_folder = 0; // counts opened folders, so a late answer for another one is dropped
    QString m_pass; // the core's last pass, after which the folder is listed again
};
