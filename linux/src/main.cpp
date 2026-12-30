#include "Appearance.h"
#include "Autostart.h"
#include "Brand.h"
#include "CoreClient.h"
#include "Device.h"
#include "FileBrowser.h"
#include "Notifier.h"
#include "Portal.h"

#include <KDBusService>
#include <KLocalizedQmlContext>
#include <KLocalizedString>
#include <KStatusNotifierItem>

#ifdef HAVE_BREEZE_ICONS
#include <BreezeIcons>
#endif

#include <QAction>
#include <QApplication>
#include <QDBusConnection>
#include <QDBusInterface>
#include <QFileInfo>
#include <QIcon>
#include <QMenu>
#include <QQmlApplicationEngine>
#include <QQmlContext>
#include <QQuickWindow>
#include <QSettings>

// Whether a tray shows our icon. Phosh and stock GNOME have none.
static bool trayHost()
{
    QDBusInterface watcher(QStringLiteral("org.kde.StatusNotifierWatcher"), QStringLiteral("/StatusNotifierWatcher"),
                           QStringLiteral("org.kde.StatusNotifierWatcher"));
    return watcher.isValid() && watcher.property("IsStatusNotifierHostRegistered").toBool();
}

int main(int argc, char* argv[])
{
    // QApplication, not QGuiApplication: the tray's context menu is a QMenu.
    QApplication app(argc, argv);
    app.setApplicationName(QStringLiteral("drive"));
    app.setApplicationDisplayName(QStringLiteral(KY_BRAND_NAME));
    app.setOrganizationDomain(QStringLiteral("kysecurity.com"));
    app.setDesktopFileName(QStringLiteral("com.kysecurity.drive"));
    app.setQuitOnLastWindowClosed(false);
#ifdef HAVE_BREEZE_ICONS
    BreezeIcons::initIcons();
#endif
    QIcon::setFallbackThemeName(QStringLiteral("breeze"));
    app.setWindowIcon(QIcon::fromTheme(QStringLiteral("com.kysecurity.drive")));
    KLocalizedString::setApplicationDomain("kydrive-desktop");
    KDBusService service(KDBusService::Unique);

    CoreClient core(CoreClient::defaultSocketPath(), QStringLiteral(KYDRIVE_SYNC_PATH));
    loadBundledFonts();
    keepNoCompiledScreens();
    Portal portal;
    FileBrowser files(&core, &portal);
    QQmlApplicationEngine engine;
    KLocalization::setupLocalizedContext(&engine);
    engine.rootContext()->setContextProperty(QStringLiteral("Core"), &core);
    engine.rootContext()->setContextProperty(QStringLiteral("brandName"), QStringLiteral(KY_BRAND_NAME));
    engine.rootContext()->setContextProperty(QStringLiteral("deviceWord"), deviceWord());
    engine.rootContext()->setContextProperty(QStringLiteral("Files"), &files);
    engine.rootContext()->setContextProperty(QStringLiteral("legal"), legalFooter());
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
    Notifier warnings;
    QObject::connect(&core, &CoreClient::warning, &warnings, [&](const QString& message) { warnings.show(QStringLiteral(KY_BRAND_NAME), message); });
    QObject::connect(&core, &CoreClient::accountChanged, &warnings, &Notifier::clear);
    QObject::connect(&autostart, &Autostart::failed, &tray, [&](const QString& message) {
        tray.showMessage(QStringLiteral(KY_BRAND_NAME), message.toHtmlEscaped(), QStringLiteral("dialog-warning"));
    });
    const auto show = [window] {
        window->show();
        window->raise();
        window->requestActivate();
    };
    // Launching the app again shows the running one's window; closing it only hides it.
    QObject::connect(&service, &KDBusService::activateRequested, window, [show](const QStringList& args) {
        if (!args.contains(Autostart::backgroundArg()))
            show();
    });
    // Without a tray the window is the only way in, whatever the core answers. Otherwise start
    // in the tray once linked; show the window to link.
    if (!Autostart::startsHidden(app.arguments(), trayHost()))
        show();
    QObject::connect(&core, &CoreClient::statusChanged, window, [&] {
        if (!core.status().value(QStringLiteral("Linked")).toBool())
            window->show();
    }, Qt::SingleShotConnection);
    core.refresh();
    return app.exec();
}
