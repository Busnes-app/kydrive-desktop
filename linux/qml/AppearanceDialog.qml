import QtQuick
import QtQuick.Controls as Controls
import QtQuick.Layouts
import org.kde.kirigami as Kirigami

// Theme pair and light/dark choice, saved by Appearance as soon as they change.
KyDialog {
    id: dialog
    title: i18n("Appearance")
    buttons: KyButton {
        theme: dialog.theme
        text: i18n("Close")
        onClicked: dialog.close()
    }

    // A control's label, above the control.
    component FieldLabel: Controls.Label {
        Layout.fillWidth: true
        Layout.bottomMargin: Kirigami.Units.smallSpacing * 1.5
        font.pixelSize: dialog.theme.typeNav
        font.weight: Font.DemiBold
        color: dialog.theme.inkStrong
    }

    FieldLabel { text: i18n("Theme") }
    // Every theme in view: no list to open, and nothing left to the platform's popup colours.
    GridLayout {
        Layout.fillWidth: true
        columns: 2
        columnSpacing: 8
        rowSpacing: 0
        uniformCellWidths: true
        Repeater {
            model: Appearance.pairs
            KyRadio {
                theme: dialog.theme
                required property var modelData
                text: modelData.name
                checked: Appearance.pair === modelData.id
                onToggled: Appearance.pair = modelData.id
            }
        }
    }
    FieldLabel { text: i18n("Light or dark"); Layout.topMargin: Kirigami.Units.gridUnit * 1.25 }
    KyRadio {
        theme: dialog.theme
        text: i18n("Match system")
        checked: Appearance.mode === "system"
        onToggled: Appearance.mode = "system"
    }
    KyRadio {
        theme: dialog.theme
        text: i18n("Light")
        checked: Appearance.mode === "light"
        onToggled: Appearance.mode = "light"
    }
    KyRadio {
        theme: dialog.theme
        text: i18n("Dark")
        checked: Appearance.mode === "dark"
        onToggled: Appearance.mode = "dark"
    }
}
