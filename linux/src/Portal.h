#pragma once

#include <QDBusUnixFileDescriptor>
#include <QObject>
#include <QStringList>
#include <QVariantMap>

#include <functional>

// The desktop portal (org.freedesktop.portal.Desktop): opening a file with another app and
// choosing files. The user picks in the desktop's own dialog; the sandbox gains nothing else.
class Portal : public QObject
{
    Q_OBJECT
public:
    using QObject::QObject;

    // Opens the file with the system's app for it; ask shows the list of apps first. error is
    // empty when it opened or the user closed the list.
    virtual void openFile(const QString& path, bool ask, bool writable, std::function<void(const QString& error)> done);
    // Lets the user choose files; none when cancelled.
    virtual void chooseFiles(const QString& title, std::function<void(const QStringList& paths, const QString& error)> done);
    // Closes the desktop's open dialogs; their done is not called.
    virtual void cancel();
};

// One portal request, from the call to its Response; it deletes itself after done.
class PortalRequest : public QObject
{
    Q_OBJECT
public:
    // response is the portal's: 0 done, 1 cancelled, 2 ended otherwise. error is set when the
    // call itself failed.
    using Done = std::function<void(uint response, const QVariantMap& results, const QString& error)>;
    PortalRequest(const QString& interface, const QVariantList& arguments, QVariantMap options, Done done, QObject* parent);
    void cancel();

private slots:
    void response(uint response, const QVariantMap& results);

private:
    void finish(uint response, const QVariantMap& results, const QString& error);
    Done m_done;
    QString m_path;
};
