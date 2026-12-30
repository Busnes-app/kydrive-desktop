import QtQuick
import QtQuick.Controls as Controls
import QtQuick.Layouts
import org.kde.kirigami as Kirigami

// The one status message: the status tint, a 1px status edge, an icon and plain text, then any
// buttons. Errors ("danger") and held deletes ("warning") both use it, as on macOS.
Rectangle {
    id: banner
    required property QtObject theme
    property string kind: "danger"
    property string text
    default property alias buttons: row.data
    readonly property color tone: kind === "warning" ? theme.warning : theme.danger

    Layout.fillWidth: true
    implicitHeight: body.implicitHeight + 2 * Kirigami.Units.gridUnit * 0.75
    radius: theme.radius
    color: kind === "warning" ? theme.c.warningSoft : theme.c.dangerSoft
    border.width: 1
    border.color: Qt.alpha(tone, 0.45)

    ColumnLayout {
        id: body
        anchors.fill: parent
        anchors.margins: Kirigami.Units.gridUnit * 0.75
        spacing: 12
        RowLayout {
            spacing: 10
            // An exclamation mark on the status colour: Breeze's status icons mask to a blank shape.
            Rectangle {
                Layout.alignment: Qt.AlignTop
                Layout.topMargin: 1
                implicitWidth: 18
                implicitHeight: 18
                radius: 9
                color: banner.tone
                Controls.Label {
                    anchors.centerIn: parent
                    text: "!"
                    font.pixelSize: 13
                    font.weight: Font.Bold
                    color: banner.theme.panel
                    Accessible.ignored: true
                }
            }
            Controls.Label {
                Layout.fillWidth: true
                text: banner.text
                textFormat: Text.PlainText
                wrapMode: Text.Wrap
                font.pixelSize: banner.theme.typeBody
                color: banner.theme.inkStrong
            }
        }
        GridLayout {
            id: row
            visible: children.length > 0
            Layout.leftMargin: banner.theme.compact ? 0 : 26
            columns: banner.theme.compact ? 1 : -1
            columnSpacing: 8
            rowSpacing: 8
        }
    }
}
