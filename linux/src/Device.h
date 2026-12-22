#pragma once

#include <QGuiApplication>
#include <QScreen>
#include <QString>

// What the app calls the machine it runs on: "phone" or "computer" only when both the desktop
// and the screen say so, else "device" (a tablet, a phone at a monitor, a very small screen).
inline QString deviceWord(bool mobileShell, const QSize& screen)
{
    const bool small = qMin(screen.width(), screen.height()) < 600;
    if (mobileShell != small)
        return QStringLiteral("device");
    return small ? QStringLiteral("phone") : QStringLiteral("computer");
}

// Plasma Mobile sets QT_QUICK_CONTROLS_MOBILE for every app; Phosh names itself.
inline bool mobileShell()
{
    const QString qt = qEnvironmentVariable("QT_QUICK_CONTROLS_MOBILE");
    return qt == QLatin1String("1") || qt == QLatin1String("true")
        || qEnvironmentVariable("XDG_CURRENT_DESKTOP").contains(QLatin1String("Phosh"), Qt::CaseInsensitive);
}

inline QString deviceWord()
{
    const QScreen* screen = QGuiApplication::primaryScreen();
    return screen ? deviceWord(mobileShell(), screen->size()) : QStringLiteral("device");
}
