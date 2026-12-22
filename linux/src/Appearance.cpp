#include "Appearance.h"

#include <QFontDatabase>
#include <QGuiApplication>
#include <QStyleHints>

namespace {
const QString kPair = QStringLiteral("appearance/pair");
const QString kMode = QStringLiteral("appearance/mode");
const QString kLegacy = QStringLiteral("theme");
const QString kDefault = QStringLiteral("heather-pair");

// Shared status colours by scheme (tokens.css --ky-{danger,success,warning}-{light,dark}).
const QColor kDangerLight(0xa8174e), kSuccessLight(0x267442), kWarningLight(0x7a5f00);
const QColor kDangerDark(0xff8fb1), kSuccessDark(0x86efac), kWarningDark(0xffd25e);

ThemeHalf light(const char* id, QRgb bg, QRgb panel, QRgb ink, QRgb inkStrong, QRgb accent, QRgb accentSoft, QColor line,
                QRgb buttonText, QColor success = kSuccessLight, QColor danger = kDangerLight)
{
    return {QString::fromLatin1(id), false, QColor(bg), QColor(panel), QColor(ink), QColor(inkStrong), QColor(accent),
            QColor(accentSoft), line, QColor(buttonText), danger, kWarningLight, success};
}

ThemeHalf dark(const char* id, QRgb bg, QRgb panel, QRgb ink, QRgb inkStrong, QRgb accent, QColor accentSoft, QColor line,
               QRgb buttonText, QColor success = kSuccessDark, QColor danger = kDangerDark)
{
    return {QString::fromLatin1(id), true, QColor(bg), QColor(panel), QColor(ink), QColor(inkStrong), QColor(accent),
            accentSoft, line, QColor(buttonText), danger, kWarningDark, success};
}

// Old names and aliases from THEME_CATALOG, so a saved name finds its half. Heather, Krotri's own
// pair, took the place of Busnes.
const QHash<QString, QString>& aliases()
{
    static const QHash<QString, QString> map{
        {QStringLiteral("Heather Light"), QStringLiteral("heather-light")}, {QStringLiteral("Heather Dark"), QStringLiteral("heather-dark")},
        {QStringLiteral("Busnes Light"), QStringLiteral("heather-light")}, {QStringLiteral("Busnes Dark"), QStringLiteral("heather-dark")},
        {QStringLiteral("busnes-light"), QStringLiteral("heather-light")}, {QStringLiteral("busnes-dark"), QStringLiteral("heather-dark")},
        {QStringLiteral("Matter Light"), QStringLiteral("light-matter")}, {QStringLiteral("Light Matter"), QStringLiteral("light-matter")},
        {QStringLiteral("Matter Dark"), QStringLiteral("dark-matter")}, {QStringLiteral("Dark Matter"), QStringLiteral("dark-matter")},
        {QStringLiteral("Current"), QStringLiteral("dark-matter")},
        {QStringLiteral("Keystone Light"), QStringLiteral("keystone-light")}, {QStringLiteral("Keystone Dark"), QStringLiteral("keystone-dark")},
        {QStringLiteral("Forest Light"), QStringLiteral("forest-light")},
        {QStringLiteral("Forest Dark"), QStringLiteral("forest")}, {QStringLiteral("Forest"), QStringLiteral("forest")},
        {QStringLiteral("Damson Light"), QStringLiteral("damson-light")}, {QStringLiteral("Damson Dark"), QStringLiteral("damson-dark")},
        {QStringLiteral("Nord Light"), QStringLiteral("paper")}, {QStringLiteral("Paper Clean"), QStringLiteral("paper")},
        {QStringLiteral("Nord Dark"), QStringLiteral("nord")}, {QStringLiteral("Nord"), QStringLiteral("nord")},
        {QStringLiteral("Nord Slate"), QStringLiteral("nord")},
    };
    return map;
}

const ThemePair* findPair(const QString& id)
{
    for (const ThemePair& p : themePairs())
        if (p.id == id)
            return &p;
    return nullptr;
}
} // namespace

const QList<ThemePair>& themePairs()
{
    // THEME_PALETTES, for the pairs a Krotri build offers (pairsForBrand('krotri')).
    static const QList<ThemePair> pairs{
        {QStringLiteral("heather-pair"), QStringLiteral("Heather"),
         light("heather-light", 0xf3f4f7, 0xffffff, 0x4c5061, 0x1b1e2b, 0x5b4482, 0xece8f5, QColor(0xc8cbd6), 0xffffff),
         dark("heather-dark", 0x1e212b, 0x282c38, 0xbcc1d4, 0xeff1f7, 0xbaa6e3, QColor(0x35314a), QColor(0x43485c), 0x1e212b)},
        {QStringLiteral("matter-pair"), QStringLiteral("Matter"),
         light("light-matter", 0xf5efe5, 0xfff8ee, 0x4c3d32, 0x2d1f15, 0x805a39, 0xe2d0b8, QColor(0xd4c7b5), 0xffffff),
         dark("dark-matter", 0x1d1b19, 0x292725, 0xcfc6bb, 0xf0e9df, 0xc29a72, QColor(0x49392c), QColor(0x45403a), 0x24170f)},
        {QStringLiteral("keystone-pair"), QStringLiteral("Keystone"),
         light("keystone-light", 0xf4f4f9, 0xffffff, 0x4b4d63, 0x181926, 0x4c42b3, 0xeae8fa, QColor(0xcacad9), 0xffffff),
         dark("keystone-dark", 0x13141f, 0x1c1e2e, 0xb5b8cf, 0xeff0fa, 0xa59eff, QColor(0x28284a), QColor(0x383a54), 0x13141f)},
        {QStringLiteral("forest-pair"), QStringLiteral("Forest"),
         light("forest-light", 0xf3f6ef, 0xfcfdf9, 0x435342, 0x203322, 0x4b6b37, 0xe2ebda, QColor(0xc5d0bc), 0xffffff, QColor(0x00737a)),
         dark("forest", 0x142018, 0x1f2f24, 0xc7dbc7, 0xe3f0df, 0x8faa74, QColor(0x3a5837), QColor(0x4f694f), 0x12200f, QColor(0x6ee0d0))},
        // Damson's danger is vermilion: the shared crimson sits too close to its berry accent.
        {QStringLiteral("damson-pair"), QStringLiteral("Damson"),
         light("damson-light", 0xf5f4f6, 0xffffff, 0x504b57, 0x1f1b24, 0x882c5b, 0xf6e5ee, QColor(0xcfc9d4), 0xffffff, kSuccessLight,
               QColor(0xbd2315)),
         dark("damson-dark", 0x1d1d26, 0x272733, 0xc2bfd0, 0xf2f0f7, 0xe391c2, QColor(0x412a3b), QColor(0x454457), 0x1d1d26,
              kSuccessDark, QColor(0xff9173))},
        {QStringLiteral("nord-pair"), QStringLiteral("Nord"),
         light("paper", 0xeceff4, 0xffffff, 0x4c566a, 0x2e3440, 0x4a6a94, 0xdbe4ef, QColor(0xc5cdd9), 0xffffff),
         dark("nord", 0x2e3440, 0x3b4252, 0xd8dee9, 0xeceff4, 0x88c0d0, QColor(136, 192, 208, 51), QColor(0x4c566a), 0x0d0f14,
              QColor(0xbcd4aa), QColor(0xecc4c8))},
    };
    return pairs;
}

QColor softTint(const QColor& status, const QColor& panel)
{
    const auto mix = [](int s, int p) { return qRound(s * 0.12 + p * 0.88); };
    return QColor(mix(status.red(), panel.red()), mix(status.green(), panel.green()), mix(status.blue(), panel.blue()));
}

ThemeChoice migrateTheme(const QString& saved)
{
    if (findPair(saved))
        return {saved, QStringLiteral("system")};
    const QString id = aliases().value(saved, saved);
    for (const ThemePair& p : themePairs()) {
        if (p.light.id == id)
            return {p.id, QStringLiteral("light")};
        if (p.dark.id == id)
            return {p.id, QStringLiteral("dark")};
    }
    return {kDefault, QStringLiteral("system")};
}

Appearance::Appearance(QSettings* settings, QObject* parent) : QObject(parent), m_settings(settings)
{
    if (m_settings->contains(kLegacy) && !m_settings->contains(kPair)) {
        m_choice = migrateTheme(m_settings->value(kLegacy).toString());
        m_settings->remove(kLegacy);
        save();
    } else {
        m_choice = {m_settings->value(kPair, kDefault).toString(), m_settings->value(kMode, QStringLiteral("system")).toString()};
    }
    // A pair or mode this build does not know falls back to the defaults.
    if (!findPair(m_choice.pair))
        m_choice.pair = kDefault;
    if (m_choice.mode != QLatin1String("light") && m_choice.mode != QLatin1String("dark"))
        m_choice.mode = QStringLiteral("system");
    connect(QGuiApplication::styleHints(), &QStyleHints::colorSchemeChanged, this, &Appearance::changed);
}

void Appearance::setPair(const QString& pair)
{
    if (pair == m_choice.pair || !findPair(pair))
        return;
    m_choice.pair = pair;
    save();
}

void Appearance::setMode(const QString& mode)
{
    if (mode == m_choice.mode || (mode != QLatin1String("system") && mode != QLatin1String("light") && mode != QLatin1String("dark")))
        return;
    m_choice.mode = mode;
    save();
}

void Appearance::save()
{
    m_settings->setValue(kPair, m_choice.pair);
    m_settings->setValue(kMode, m_choice.mode);
    emit changed();
}

// System follows the desktop; an unknown scheme stays dark, as before.
bool Appearance::dark() const
{
    if (m_choice.mode != QLatin1String("system"))
        return m_choice.mode == QLatin1String("dark");
    return QGuiApplication::styleHints()->colorScheme() != Qt::ColorScheme::Light;
}

const ThemeHalf& Appearance::half() const
{
    const ThemePair* p = findPair(m_choice.pair);
    return dark() ? p->dark : p->light;
}

QVariantMap Appearance::colors() const
{
    const ThemeHalf& h = half();
    return {
        {QStringLiteral("bg"), h.bg}, {QStringLiteral("panel"), h.panel}, {QStringLiteral("ink"), h.ink},
        {QStringLiteral("inkStrong"), h.inkStrong}, {QStringLiteral("accent"), h.accent}, {QStringLiteral("accentSoft"), h.accentSoft},
        {QStringLiteral("line"), h.line}, {QStringLiteral("buttonText"), h.buttonText},
        {QStringLiteral("danger"), h.danger}, {QStringLiteral("warning"), h.warning}, {QStringLiteral("success"), h.success},
        {QStringLiteral("dangerSoft"), softTint(h.danger, h.panel)}, {QStringLiteral("warningSoft"), softTint(h.warning, h.panel)},
        {QStringLiteral("successSoft"), softTint(h.success, h.panel)},
    };
}

QVariantList Appearance::pairs() const
{
    QVariantList list;
    for (const ThemePair& p : themePairs())
        list << QVariantMap{{QStringLiteral("id"), p.id}, {QStringLiteral("name"), p.name}};
    return list;
}

void loadBundledFonts()
{
    for (const char* weight : {"Regular", "Medium", "SemiBold", "Bold"}) {
        const QString file = QStringLiteral(":/fonts/SpaceGrotesk-%1.ttf").arg(QLatin1String(weight));
        if (QFontDatabase::addApplicationFont(file) == -1)
            qWarning("loadBundledFonts: failed to load %s", qPrintable(file));
    }
}
