import QtQuick
import QtQuick.Controls as Controls
import QtQuick.Layouts

// Radios mark the choice in the accent, as ky-ui's do.
Controls.RadioButton {
    id: radio
    required property QtObject theme
    leftPadding: 0   // the circle lines up with the labels above
    Layout.fillWidth: true
    Layout.minimumHeight: radio.theme.compact ? radio.theme.controlHeight : 28
    contentItem: Controls.Label {
        leftPadding: radio.indicator.width + 10
        text: radio.text
        verticalAlignment: Text.AlignVCenter
        font.pixelSize: radio.theme.typeBody
        color: radio.theme.inkStrong
    }
    indicator: Rectangle {
        implicitWidth: 18
        implicitHeight: 18
        x: radio.leftPadding
        y: radio.topPadding + (radio.availableHeight - height) / 2
        radius: width / 2
        color: radio.theme.panel
        border.width: radio.checked ? 2 : 1
        border.color: radio.checked || radio.visualFocus ? radio.theme.accent : radio.theme.ink
        Rectangle {
            anchors.centerIn: parent
            width: 8
            height: 8
            radius: 4
            color: radio.theme.accent
            visible: radio.checked
        }
    }
}
