#include "Appearance.h"
#include "Autostart.h"
#include "Brand.h"
#include "CoreClient.h"

#include <KDBusService>
#include <KLocalizedQmlContext>
#include <KLocalizedString>
#include <KStatusNotifierItem>

#include <QAction>
#include <QApplication>
#include <QFileInfo>
#include <QIcon>
#include <QMenu>
#include <QQmlApplicationEngine>
#include <QQmlContext>
#include <QQuickWindow>
#include <QSettings>

int main(int argc, char* argv[])
{
    // QApplication, not QGuiApplication: the tray's context menu is a QMenu.
    QApplication app(argc, argv);
    app.setApplicationName(QStringLiteral("drive"));
    app.setApplicationDisplayName(QStringLiteral(KY_BRAND_NAME));
    app.setOrganizationDomain(QStringLiteral("kysecurity.com"));
    app.setDesktopFileName(QStringLiteral("com.kysecurity.drive"));
    app.setQuitOnLastWindowClosed(false);
    QIcon::setFallbackThemeName(QStringLiteral("breeze"));
    app.setWindowIcon(QIcon::fromTheme(QStringLiteral("com.kysecurity.drive")));
    KLocalizedString::setApplicationDomain("kydrive-desktop");
    KDBusService service(KDBusService::Unique);

    CoreClient core(CoreClient::defaultSocketPath(), QStringLiteral(KYDRIVE_SYNC_PATH));
    loadBundledFonts();
    QQmlApplicationEngine engine;
    KLocalization::setupLocalizedContext(&engine);
    engine.rootContext()->setContextProperty(QStringLiteral("Core"), &core);
    engine.rootContext()->setContextProperty(QStringLiteral("brandName"), QStringLiteral(KY_BRAND_NAME));
    QSettings settings;
    Appearance appearance(&settings);
    engine.rootContext()->setContextProperty(QStringLiteral("Appearance"), &appearance);
    Autostart autostart(Autostart::defaultFile(), QCoreApplication::applicationFilePath(), QFileInfo::exists(QStringLiteral("/.flatpak-info")));
    engine.rootContext()->setContextProperty(QStringLiteral("Autostart"), &autostart);
    autostart.refresh();
    engine.load(QUrl(QStringLiteral("qrc:/qml/Main.qml")));
    if (engine.rootObjects().isEmpty())
        return 1;
    auto* window = qobject_cast<QQuickWindow*>(engine.rootObjects().constFirst());

    KStatusNotifierItem tray(QStringLiteral("com.kysecurity.drive"));
    tray.setIconByName(QStringLiteral("com.kysecurity.drive"));
    tray.setTitle(QStringLiteral(KY_BRAND_NAME));
    tray.setCategory(KStatusNotifierItem::ApplicationStatus);
    tray.setStatus(KStatusNotifierItem::Active);
    tray.setAssociatedWindow(window);
    tray.setStandardActionsEnabled(true);
    auto* menu = new QMenu;
    menu->addAction(i18n("Open KyDrive folder"), &core, &CoreClient::openFolder);
    menu->addAction(i18n("Open in browser"), &core, &CoreClient::openInBrowser);
    QAction* pause = menu->addAction(i18n("Pause syncing"));
    pause->setCheckable(true);
    QObject::connect(pause, &QAction::triggered, &core, &CoreClient::pause);
    tray.setContextMenu(menu);
    QObject::connect(&tray, &KStatusNotifierItem::quitRequested, &app, &QCoreApplication::quit);

    const auto tip = [&] {
        const QVariantMap s = core.status();
        pause->setChecked(s.value(QStringLiteral("Paused")).toBool());
        // A core that stopped answering never shows its last state.
        tray.setToolTip(QStringLiteral("com.kysecurity.drive"), QStringLiteral(KY_BRAND_NAME),
                        !core.connected() ? i18n("Not running")
                        : s.value(QStringLiteral("Linked")).toBool() ? s.value(QStringLiteral("State")).toString() : i18n("Not linked"));
    };
    QObject::connect(&core, &CoreClient::statusChanged, &tray, tip);
    QObject::connect(&core, &CoreClient::connectedChanged, &tray, tip);
    QObject::connect(&core, &CoreClient::warning, &tray, [&](const QString& message) {
        tray.showMessage(QStringLiteral(KY_BRAND_NAME), message, QStringLiteral("dialog-warning"));
    });
    QObject::connect(&autostart, &Autostart::failed, &tray, [&](const QString& message) {
        tray.showMessage(QStringLiteral(KY_BRAND_NAME), message.toHtmlEscaped(), QStringLiteral("dialog-warning"));
    });
    // Launching the app again shows the running one's window.
    QObject::connect(&service, &KDBusService::activateRequested, window, [window] {
        window->show();
        window->raise();
        window->requestActivate();
    });
    // Start in the tray once linked; show the window to link.
    QObject::connect(&core, &CoreClient::statusChanged, window, [&] {
        if (!core.status().value(QStringLiteral("Linked")).toBool())
            window->show();
    }, Qt::SingleShotConnection);
    core.refresh();
    return app.exec();
}
