import QtQuick
import QtQuick.Controls as Controls
import QtQuick.Layouts
import org.kde.kirigami as Kirigami

// The suite's dialog: a panel with the title and a close button above the content, and the
// buttons under it. On a phone it takes the window's width.
Kirigami.Dialog {
    id: dialog
    required property QtObject theme
    default property alias content: column.data
    property alias buttons: buttonRow.data
    // ky-ui's card padding, so the content never touches the dialog's edge.
    padding: theme.compact ? 16 : Kirigami.Units.gridUnit * 1.5
    preferredWidth: Math.min(Kirigami.Units.gridUnit * 22, (parent ? parent.width : 400) - 24)
    maximumWidth: preferredWidth // long text wraps instead of widening it
    // Centred by the height the content asks for, as newer Kirigami does. Kirigami 6.24 uses
    // the height the popup got, which itself depends on where it is: in a low window the two
    // chased each other while the dialog opened.
    y: parent ? Math.round((parent.height - implicitHeight) / 2) + Kirigami.Units.gridUnit * 2 * (1 - opacity) : 0
    // A popup takes neither the window's painted Theme nor its palette.
    palette.window: theme.panel
    palette.windowText: theme.inkStrong
    palette.base: theme.panel
    palette.text: theme.inkStrong
    palette.button: theme.panel
    palette.buttonText: theme.inkStrong
    palette.highlight: theme.accent
    palette.highlightedText: theme.buttonText
    Component.onCompleted: {
        for (const item of [dialog, dialog.header, dialog.contentItem, dialog.footer])
            if (item)
                dialog.theme.paint(item.Kirigami.Theme, () => dialog.theme.panel)
    }
    // The default background ignores a painted Theme.
    background: Kirigami.ShadowedRectangle {
        color: dialog.theme.panel
        radius: dialog.theme.radius
        border.color: dialog.theme.line
        border.width: 1
        shadow.size: Kirigami.Units.gridUnit
        shadow.color: Qt.rgba(0, 0, 0, 0.3)
    }

    // The title at ky-ui's section size, inset like the content; the close button stays.
    header: Controls.Control {
        leftPadding: dialog.padding
        rightPadding: dialog.padding / 2
        topPadding: dialog.theme.compact ? 8 : dialog.padding
        contentItem: RowLayout {
            Controls.Label {
                Layout.fillWidth: true
                text: dialog.title
                textFormat: Text.PlainText // it may be a file's name
                wrapMode: Text.Wrap
                font.pixelSize: dialog.theme.typeSection
                font.weight: Font.DemiBold
                color: dialog.theme.inkStrong
            }
            Controls.ToolButton {
                Layout.preferredWidth: dialog.theme.controlHeight
                Layout.preferredHeight: dialog.theme.controlHeight
                icon.name: "dialog-close"
                icon.color: dialog.theme.inkStrong
                text: i18n("Close")
                display: Controls.AbstractButton.IconOnly
                onClicked: dialog.close()
            }
        }
    }

    footer: Controls.Control {
        leftPadding: dialog.padding
        rightPadding: dialog.padding
        // Without buttons it takes no room; the content has its own padding.
        topPadding: buttonRow.implicitHeight > 0 ? 8 : 0
        bottomPadding: buttonRow.implicitHeight > 0 ? dialog.padding : 0
        contentItem: Item {
            implicitHeight: buttonRow.implicitHeight
            RowLayout {
                id: buttonRow
                anchors.right: parent.right
                width: dialog.theme.compact ? parent.width : implicitWidth
                spacing: Kirigami.Units.smallSpacing * 2
                layoutDirection: Qt.RightToLeft // the first button sits rightmost
            }
        }
    }

    ColumnLayout {
        id: column
        spacing: 0
    }
}
