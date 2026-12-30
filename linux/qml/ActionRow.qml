import QtQuick
import QtQuick.Controls as Controls
import QtQuick.Layouts
import org.kde.kirigami as Kirigami

// An action as a touch row; a checkable one says On or Off.
Controls.AbstractButton {
    id: row
    required property QtObject theme
    Layout.fillWidth: true
    implicitHeight: 48
    leftPadding: 16
    rightPadding: 16
    Accessible.role: checkable ? Accessible.CheckBox : Accessible.Button
    Accessible.name: text
    contentItem: RowLayout {
        spacing: 12
        Kirigami.Icon {
            implicitWidth: 20
            implicitHeight: 20
            source: row.icon.name
            isMask: true
            color: row.icon.color.a > 0 ? row.icon.color : row.theme.ink
        }
        Controls.Label {
            Layout.fillWidth: true
            text: row.text
            textFormat: Text.PlainText
            elide: Text.ElideRight
            font.pixelSize: row.theme.typeBody
            color: row.icon.color.a > 0 ? row.icon.color : row.theme.inkStrong
        }
        Controls.Label {
            visible: row.checkable
            text: row.checked ? i18n("On") : i18n("Off")
            font.pixelSize: row.theme.typeBody
            font.weight: row.checked ? Font.DemiBold : Font.Normal
            color: row.checked ? row.theme.inkStrong : row.theme.ink
        }
    }
    background: Rectangle {
        radius: row.theme.radius
        color: row.down || row.hovered ? Qt.tint(row.theme.panel, Qt.alpha(row.theme.inkStrong, 0.06)) : "transparent"
        border.width: row.visualFocus ? 2 : 0
        border.color: row.theme.accent
    }
}
