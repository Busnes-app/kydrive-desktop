import QtQuick
import QtQuick.Controls as Controls
import org.kde.kirigami as Kirigami

// A button with an icon alone; text is its name, for screen readers and as a tooltip.
Controls.AbstractButton {
    id: control
    required property QtObject theme
    implicitWidth: 44
    implicitHeight: 44
    opacity: enabled ? 1 : 0.5
    Accessible.role: Accessible.Button
    Accessible.name: text
    Controls.ToolTip.visible: hovered && !theme.compact
    Controls.ToolTip.text: text
    Controls.ToolTip.delay: Kirigami.Units.toolTipDelay
    contentItem: Item {
        Kirigami.Icon {
            anchors.centerIn: parent
            width: 22
            height: 22
            source: control.icon.name
            isMask: true
            color: control.theme.inkStrong
        }
    }
    background: Rectangle {
        radius: control.theme.controlRadius
        color: control.down || control.hovered ? Qt.tint(control.theme.panel, Qt.alpha(control.theme.inkStrong, 0.06)) : "transparent"
        border.width: control.visualFocus ? 2 : 0
        border.color: control.theme.accent
    }
}
