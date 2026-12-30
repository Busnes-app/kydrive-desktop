import QtQuick
import QtQuick.Controls as Controls

// The suite's checkbox, drawn from the theme so it shows on every panel in every style:
// a line in ink, filled with the accent once checked.
Controls.CheckBox {
    id: control
    required property QtObject theme
    leftPadding: 0
    indicator: Rectangle {
        implicitWidth: 20
        implicitHeight: 20
        x: control.leftPadding
        y: control.topPadding + (control.availableHeight - height) / 2
        radius: 4
        color: control.checked ? control.theme.accent : control.theme.panel
        border.width: control.visualFocus ? 2 : 1
        border.color: control.visualFocus ? control.theme.inkStrong : control.checked ? control.theme.accent : control.theme.ink
        Controls.Label {
            anchors.centerIn: parent
            visible: control.checked
            text: "✓"
            font.pixelSize: 15
            font.weight: Font.Bold
            color: control.theme.buttonText
            Accessible.ignored: true
        }
    }
}
