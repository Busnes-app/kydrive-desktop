#pragma once

#include <QObject>
#include <QString>
#include <QStringList>
#include <QVariantMap>

#include <optional>

// Start at login: a setting, off until the user turns it on. A native install writes or
// removes an XDG autostart entry; the Flatpak asks the Background portal, which manages the
// entry on the host and answers whether autostart is now on.
class Autostart : public QObject
{
    Q_OBJECT
    Q_PROPERTY(bool enabled READ enabled NOTIFY enabledChanged)

public:
    // file is the autostart entry, exec the command it runs; flatpak uses the portal instead.
    Autostart(const QString& file, const QString& exec, bool flatpak, QObject* parent = nullptr);
    // The entry for this app in the user's XDG autostart directory.
    static QString defaultFile();

    bool enabled() const;
    Q_INVOKABLE void setEnabled(bool on);
    // At start: the Flatpak checks its last answer with the portal again; a native entry from
    // before --background gains it.
    void refresh();

    // The autostart entry's argument: start without a window.
    static QString backgroundArg() { return QStringLiteral("--background"); }
    // Whether a start waits out of sight for the core's answer. Without a tray only the
    // autostart entry does; the user who tapped the icon must see a window.
    static bool startsHidden(const QStringList& args, bool tray) { return tray || args.contains(backgroundArg()); }

signals:
    void enabledChanged();
    void failed(const QString& message);

private Q_SLOTS:
    void portalResponse(uint response, const QVariantMap& results);

private:
    QString m_file;
    QString m_exec;
    bool m_flatpak;
    QString m_request; // the portal request waiting for its answer; empty when none is
    std::optional<bool> m_next; // the user's latest wish while a request was open
    bool m_asked = false; // that request asked to turn it on
    bool m_quiet = false; // that request is refresh()'s check, not the user's
};
