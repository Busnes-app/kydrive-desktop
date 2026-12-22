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

    // Radios mark the choice in the accent, as ky-ui's do.
    component AccentRadio: Controls.RadioButton {
        id: radio
        leftPadding: 0   // the circle lines up with the labels above
        Layout.fillWidth: true
        Layout.minimumHeight: dialog.theme.compact ? dialog.theme.controlHeight : 28
        contentItem: Controls.Label {
            leftPadding: radio.indicator.width + 10
            text: radio.text
            verticalAlignment: Text.AlignVCenter
            font.pixelSize: dialog.theme.typeBody
            color: dialog.theme.inkStrong
        }
        indicator: Rectangle {
            implicitWidth: 18
            implicitHeight: 18
            x: radio.leftPadding
            y: radio.topPadding + (radio.availableHeight - height) / 2
            radius: width / 2
            color: dialog.theme.panel
            border.width: radio.checked ? 2 : 1
            border.color: radio.checked || radio.visualFocus ? dialog.theme.accent : dialog.theme.ink
            Rectangle {
                anchors.centerIn: parent
                width: 8
                height: 8
                radius: 4
                color: dialog.theme.accent
                visible: radio.checked
            }
        }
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
            AccentRadio {
                required property var modelData
                text: modelData.name
                checked: Appearance.pair === modelData.id
                onToggled: Appearance.pair = modelData.id
            }
        }
    }
    FieldLabel { text: i18n("Light or dark"); Layout.topMargin: Kirigami.Units.gridUnit * 1.25 }
    AccentRadio {
        text: i18n("Match system")
        checked: Appearance.mode === "system"
        onToggled: Appearance.mode = "system"
    }
    AccentRadio {
        text: i18n("Light")
        checked: Appearance.mode === "light"
        onToggled: Appearance.mode = "light"
    }
    AccentRadio {
        text: i18n("Dark")
        checked: Appearance.mode === "dark"
        onToggled: Appearance.mode = "dark"
    }
}
