import QtQuick
import QtQuick.Controls as Controls
import QtQuick.Layouts
import org.kde.kirigami as Kirigami

// The app window: link this computer, then choose workspaces, answer held deletes, see
// conflicts and unlink. Everything shown comes from the core (Core = CoreClient).
Kirigami.ApplicationWindow {
    id: root
    title: brandName
    width: Kirigami.Units.gridUnit * 30
    height: Kirigami.Units.gridUnit * 36
    property bool addingAccount: false
    // A phone in either orientation, or touch: one column of 44px controls, and every action on
    // the page itself, since Phosh has no tray and an overflow menu is easy to miss.
    readonly property bool compact: width < 450 || height < 450 || Kirigami.Settings.isMobile || Kirigami.Settings.tabletMode
    readonly property bool linked: Core.status.Linked === true
    // Before the first link there is nothing to list or add to: the link form does it.
    readonly property bool hasAccounts: Core.accounts.length > 0 || linked || signedOut || addingAccount
    // The server a link goes to without asking: a revoked account's own (the core restores its
    // link there), else the Krotri build's. Empty in the Ky build, which asks.
    readonly property string fixedServer: Core.hostedServer === "" ? ""
        : !addingAccount && Core.status.State === "revoked" && Core.status.Server ? Core.status.Server : Core.hostedServer
    // KyDrive stopped accepting this computer's credential: sign in again to the same account.
    readonly property bool signedOut: Core.status.State === "signed_out" && !!Core.status.Server

    Connections {
        target: Core
        function onLinkingChanged() { if (!Core.linking && Core.error === "") root.addingAccount = false }
    }
    onLinkedChanged: if (linked) Core.loadWorkspaces()
    function showAppearance() {
        appearanceDialog.open()
    }

    // Why start at login did not change; also a notification, which a phone may not show.
    property string autostartError: ""
    Connections {
        target: Autostart
        function onFailed(message) { root.autostartError = message }
    }

    Theme { id: theme; compact: root.compact }
    // For components with their own "theme" property, where a bare "theme" would mean their own.
    readonly property QtObject ky: theme
    readonly property int gutter: compact ? 16 : Kirigami.Units.gridUnit // a card row's side margin
    // Controls, the toolbar and dialogs draw from the window palette, not Kirigami.Theme.
    palette.window: theme.bg
    palette.windowText: theme.inkStrong
    palette.base: theme.panel
    palette.alternateBase: theme.bg
    palette.text: theme.inkStrong
    palette.button: theme.panel
    palette.buttonText: theme.inkStrong
    palette.highlight: theme.accent
    palette.highlightedText: theme.buttonText
    palette.placeholderText: theme.ink
    font.family: "Space Grotesk"   // bundled; see loadBundledFonts
    font.pixelSize: theme.typeBody

    Kirigami.Action {
        id: folderAction
        text: i18n("Open folder")
        icon.name: "folder-symbolic"
        visible: root.linked
        onTriggered: Core.openFolder()
    }
    Kirigami.Action {
        id: browserAction
        text: i18n("Open in browser")
        icon.name: "internet-services-symbolic"
        visible: root.linked
        onTriggered: Core.openInBrowser()
    }
    Kirigami.Action {
        id: pauseAction
        text: Core.status.Paused ? i18n("Resume") : i18n("Pause")
        icon.name: Core.status.Paused ? "media-playback-start-symbolic" : "media-playback-pause-symbolic"
        visible: root.linked
        onTriggered: Core.pause(!Core.status.Paused)
    }
    Kirigami.Action {
        id: unlinkAction
        text: i18n("Unlink…")
        icon.name: "network-disconnect-symbolic"
        icon.color: theme.danger
        visible: root.linked || root.signedOut
        onTriggered: unlinkDialog.open()
    }
    Kirigami.Action {
        id: loginAction
        text: i18n("Start at login")
        icon.name: "system-run-symbolic"
        checkable: true
        checked: Autostart.enabled
        displayHint: Kirigami.DisplayHint.AlwaysHide
        onTriggered: {
            root.autostartError = ""
            Autostart.setEnabled(checked)
            checked = Qt.binding(() => Autostart.enabled)
        }
    }
    Kirigami.Action {
        id: appearanceAction
        text: i18n("Appearance")
        icon.name: "preferences-desktop-theme-global-symbolic"
        displayHint: Kirigami.DisplayHint.AlwaysHide
        onTriggered: root.showAppearance()
    }
    Kirigami.Action {
        id: quitAction
        text: i18n("Quit")
        icon.name: "application-exit-symbolic"
        displayHint: Kirigami.DisplayHint.AlwaysHide
        onTriggered: Qt.quit()
    }
    // Every function of the app that is not a control on the page: the toolbar's actions, or
    // the rows of the page's last card in a compact window.
    readonly property list<QtObject> appActions: [folderAction, browserAction, pauseAction, unlinkAction, loginAction, appearanceAction, quitAction]

    pageStack.initialPage: Kirigami.ScrollablePage {
        id: page
        title: root.linked || root.signedOut ? Core.status.Server : i18n("Link this computer")
        background: Rectangle { color: theme.bg }
        Component.onCompleted: theme.paint(Kirigami.Theme, () => theme.bg)

        // ky-ui's content inset, and the column capped at 720px on a wide window.
        readonly property int inset: root.compact ? 16 : Kirigami.Units.gridUnit * 2
        leftPadding: Math.max(inset, (width - 720) / 2)
        rightPadding: leftPadding
        topPadding: inset
        bottomPadding: inset

        // An on-screen keyboard shrinks the window: keep the field being typed in, and its
        // label, in view.
        function revealField() {
            const field = root.activeFocusItem
            if (!(field instanceof KyField))
                return
            const top = field.mapToItem(flickable.contentItem, 0, 0).y - 40
            const bottom = top + 40 + field.height + 12
            if (bottom > flickable.contentY + flickable.height)
                flickable.contentY = bottom - flickable.height
            if (top < flickable.contentY)
                flickable.contentY = Math.max(top, flickable.originY)
        }
        Connections {
            target: root
            function onActiveFocusItemChanged() { Qt.callLater(page.revealField) }
        }
        Connections {
            target: page.flickable
            function onHeightChanged() { Qt.callLater(page.revealField) }
        }

        // The brand row: logo tile and ink wordmark, nothing under it; the page name is below.
        // The actions sit beside it, or on the page in a compact window.
        globalToolBarStyle: Kirigami.ApplicationHeaderStyle.None
        header: Controls.Control {
            Component.onCompleted: theme.paint(Kirigami.Theme, () => theme.panel)
            leftPadding: root.compact ? 16 : Kirigami.Units.gridUnit
            rightPadding: Kirigami.Units.smallSpacing * 2
            implicitHeight: 48
            background: Rectangle {
                color: theme.panel
                Hairline { theme: root.ky; anchors.bottom: parent.bottom }
            }
            contentItem: RowLayout {
                spacing: Kirigami.Units.smallSpacing * 2
                Image {
                    source: "qrc:/qml/kydrive.png"
                    sourceSize: Qt.size(56, 56)
                    Layout.preferredWidth: 28
                    Layout.preferredHeight: 28
                    smooth: true
                    mipmap: true
                }
                Controls.Label {
                    text: brandName
                    Layout.fillWidth: root.compact
                    font.pixelSize: theme.typeSection
                    font.weight: Font.Bold
                    color: theme.inkStrong
                }
                Kirigami.ActionToolBar {
                    visible: !root.compact
                    Layout.fillWidth: true
                    alignment: Qt.AlignRight
                    actions: root.appActions
                }
            }
        }

        ColumnLayout {
            spacing: Kirigami.Units.gridUnit * 1.5

            SectionTitle { theme: root.ky; visible: root.hasAccounts; text: i18n("Accounts") }
            Repeater {
                model: Core.accounts
                delegate: KyButton {
                    required property var modelData
                    theme: root.ky
                    Layout.fillWidth: true
                    text: modelData.User + " — " + modelData.Server + (modelData.OrgID ? " — " + modelData.OrgID : "") + (Core.status.AccountID === modelData.ID ? i18n(" (selected)") : "")
                    enabled: !Core.linking
                    onClicked: { root.addingAccount = false; Core.selectAccount(modelData.ID) }
                }
            }
            KyButton {
                theme: root.ky
                visible: root.hasAccounts
                text: root.addingAccount ? i18n("Cancel adding account") : i18n("Add account")
                enabled: !Core.linking
                onClicked: root.addingAccount = !root.addingAccount
            }
            // The page head: the linked server (or the link step) and the connection state.
            ColumnLayout {
                Layout.fillWidth: true
                spacing: Kirigami.Units.smallSpacing * 2
                Controls.Label {
                    Layout.fillWidth: true
                    text: root.linked || root.signedOut ? (Core.status.Server || "") : i18n("Link this computer")
                    textFormat: Text.PlainText
                    wrapMode: Text.Wrap
                    font.pixelSize: theme.typeTitle
                    font.weight: Font.DemiBold
                    color: theme.inkStrong
                }
                // A dot in the status colour beside the word, never colour alone.
                RowLayout {
                    visible: root.linked || root.signedOut
                    spacing: Kirigami.Units.smallSpacing * 2
                    readonly property string state: Core.status.Paused ? "paused" : (Core.status.State || "")
                    Rectangle {
                        implicitWidth: 8
                        implicitHeight: 8
                        radius: 4
                        color: ({idle: theme.success, syncing: theme.accent, paused: theme.warning,
                                 error: theme.danger, revoked: theme.danger, signed_out: theme.danger})[parent.state] || theme.ink
                    }
                    Controls.Label {
                        text: i18n("Status: %1", ({signed_out: i18n("signed out")})[parent.state] || parent.state)
                        textFormat: Text.PlainText
                        font.pixelSize: theme.typeMeta
                        color: theme.ink
                    }
                }
            }

            Banner {
                theme: root.ky
                visible: root.autostartError !== ""
                text: root.autostartError
            }
            Banner {
                theme: root.ky
                kind: "danger"
                readonly property string raw: Core.error !== "" ? Core.error : (Core.status.Error || "")
                visible: raw !== ""
                text: raw
            }

            // The large-delete guard: deletes wait here until the user answers.
            Repeater {
                model: root.linked ? (Core.status.Workspaces || []) : []
                delegate: Banner {
                    required property var modelData
                    theme: root.ky
                    kind: "warning"
                    visible: modelData.HeldDeletes > 0
                    text: i18n("%1 items were deleted from %2 on this computer.", modelData.HeldDeletes, modelData.Name)
                    KyButton {
                        theme: root.ky
                        kind: "danger"
                        text: i18n("Delete from %1 too", brandName)
                        onClicked: Core.confirmDeletes(modelData.ID, true)
                    }
                    KyButton {
                        theme: root.ky
                        text: i18n("Restore them")
                        onClicked: Core.confirmDeletes(modelData.ID, false)
                    }
                }
            }

            // A workspace suspected lost: paused with its files kept, never taken for a synced one.
            Repeater {
                model: root.linked ? (Core.status.Workspaces || []) : []
                delegate: Banner {
                    required property var modelData
                    theme: root.ky
                    kind: "warning"
                    visible: modelData.AccessCheck === true
                    text: i18n("Access to %1 is being checked; syncing is paused and its files are kept.", modelData.Name)
                          + (modelData.Unuploaded > 0 ? " " + i18np("1 file added or edited here has not uploaded.", "%1 files added or edited here have not uploaded.", modelData.Unuploaded) : "")
                }
            }

            // Signed out: the browser signs in to the same account; the workspaces stay.
            Card {
                theme: root.ky
                visible: root.signedOut
                Controls.Label {
                    Layout.fillWidth: true
                    wrapMode: Text.WordWrap
                    font.pixelSize: theme.typeBody
                    color: theme.inkStrong
                    text: i18n("%1 no longer accepts this computer's sign-in. Sign in again with the same account to keep syncing your workspaces.", brandName)
                }
                ButtonRow {
                    Layout.topMargin: Kirigami.Units.gridUnit
                    KyButton {
                        theme: root.ky
                        kind: "primary"
                        text: Core.linking ? i18n("Waiting for approval in your browser…") : i18n("Sign in again")
                        enabled: !Core.linking
                        onClicked: Core.signIn()
                    }
                    KyButton {
                        theme: root.ky
                        visible: Core.linking
                        text: i18n("Cancel")
                        onClicked: Core.cancelLink()
                    }
                }
            }

            // Not linked: the browser does the sign-in and approval.
            Card {
                theme: root.ky
                visible: root.addingAccount || (!root.linked && !root.signedOut)
                // Each label sits above its full-width field.
                FieldLabel { theme: root.ky; visible: server.visible; text: i18n("%1 address", brandName) }
                KyField {
                    id: server
                    visible: root.fixedServer === ""
                    theme: root.ky
                    Layout.fillWidth: true
                    Accessible.name: i18n("%1 address", brandName)
                    placeholderText: "https://drive.example.com"
                    enabled: !Core.linking
                }
                FieldLabel { theme: root.ky; text: i18n("Computer name"); Layout.topMargin: server.visible ? Kirigami.Units.gridUnit : 0 }
                KyField {
                    id: deviceName
                    theme: root.ky
                    Layout.fillWidth: true
                    Accessible.name: i18n("Computer name")
                    placeholderText: i18n("This computer's name")
                    enabled: !Core.linking
                }
                ButtonRow {
                    Layout.topMargin: Kirigami.Units.gridUnit * 1.5
                    KyButton {
                        theme: root.ky
                        kind: "primary"
                        text: Core.linking ? i18n("Waiting for approval in your browser…") : i18n("Link")
                        readonly property string target: root.fixedServer || server.text
                        enabled: !Core.linking && target !== ""
                        onClicked: {
                            if (root.addingAccount) Core.addAccount(target, deviceName.text)
                            else Core.link(target, deviceName.text)
                        }
                    }
                    KyButton {
                        theme: root.ky
                        visible: Core.linking
                        text: i18n("Cancel")
                        onClicked: Core.cancelLink()
                    }
                }
            }

            ColumnLayout {
                visible: root.linked
                Layout.fillWidth: true
                spacing: Kirigami.Units.smallSpacing * 2
                SectionTitle { theme: root.ky; text: i18n("Workspaces on this computer") }
                Card {
                    theme: root.ky
                    padding: 0
                    Repeater {
                        id: choices
                        model: root.linked ? Core.workspaces : []
                        // The name sits in its own plain-text label; a CheckBox's text may render markup.
                        delegate: Item {
                            required property var modelData
                            required property int index
                            property alias checked: box.checked
                            Layout.fillWidth: true
                            implicitHeight: Math.max(48, name.implicitHeight + 16)
                            Hairline { theme: root.ky; visible: index > 0 }
                            RowLayout {
                                anchors.fill: parent
                                anchors.leftMargin: root.gutter
                                anchors.rightMargin: root.gutter
                                spacing: Kirigami.Units.smallSpacing * 2
                                KyCheckBox {
                                    id: box
                                    theme: root.ky
                                    Layout.fillHeight: true
                                    Accessible.name: modelData.Name
                                    checked: modelData.Chosen
                                }
                                Controls.Label {
                                    id: name
                                    Layout.fillWidth: true
                                    Layout.fillHeight: true
                                    verticalAlignment: Text.AlignVCenter
                                    text: modelData.Name
                                    textFormat: Text.PlainText
                                    wrapMode: Text.Wrap
                                    font.pixelSize: theme.typeBody
                                    color: theme.inkStrong
                                    TapHandler { onTapped: box.toggle() } // the whole row is the target
                                }
                            }
                        }
                    }
                    Hairline { theme: root.ky; Layout.fillWidth: true }
                    ColumnLayout {
                        Layout.fillWidth: true
                        Layout.margins: root.gutter
                        spacing: Kirigami.Units.gridUnit * 0.75
                        Controls.Label {
                            Layout.fillWidth: true
                            wrapMode: Text.WordWrap
                            font.pixelSize: theme.typeMeta
                            color: theme.ink
                            text: i18n("Unchecking a workspace removes its files from this computer. Edits that never uploaded are kept in the Unsynced folder.")
                        }
                        ButtonRow {
                            KyButton {
                                theme: root.ky
                                kind: "primary"
                                text: i18n("Apply")
                                // An empty list is one that did not load: applying it would remove every workspace.
                                enabled: choices.count > 0
                                onClicked: {
                                    let ids = []
                                    for (let i = 0; i < choices.count; i++)
                                        if (choices.itemAt(i).checked)
                                            ids.push(choices.itemAt(i).modelData.ID)
                                    Core.choose(ids)
                                }
                            }
                            KyButton {
                                theme: root.ky
                                text: i18n("Reload")
                                onClicked: Core.loadWorkspaces()
                            }
                        }
                    }
                }
            }

            ColumnLayout {
                visible: root.linked && Core.conflicts.length > 0
                Layout.fillWidth: true
                spacing: Kirigami.Units.smallSpacing * 2
                SectionTitle { theme: root.ky; text: i18n("Conflicts and kept files") }
                Card {
                    theme: root.ky
                    padding: 0
                    Repeater {
                        model: root.linked ? Core.conflicts : []
                        delegate: Item {
                            required property var modelData
                            required property int index
                            Layout.fillWidth: true
                            implicitHeight: conflict.implicitHeight + Kirigami.Units.gridUnit * 1.5
                            Hairline { theme: root.ky; visible: index > 0 }
                            ColumnLayout {
                                id: conflict
                                anchors.left: parent.left
                                anchors.right: parent.right
                                anchors.verticalCenter: parent.verticalCenter
                                anchors.leftMargin: root.gutter
                                anchors.rightMargin: root.gutter
                                spacing: 2
                                Controls.Label {
                                    Layout.fillWidth: true
                                    wrapMode: Text.Wrap
                                    font.pixelSize: theme.typeBody
                                    color: theme.inkStrong
                                    textFormat: Text.PlainText
                                    text: modelData.Path
                                }
                                Controls.Label {
                                    Layout.fillWidth: true
                                    wrapMode: Text.Wrap
                                    font.pixelSize: theme.typeMeta
                                    color: theme.ink
                                    textFormat: Text.PlainText
                                    text: modelData.Detail
                                }
                            }
                        }
                    }
                }
            }

            // Phones: the toolbar's actions as rows.
            ColumnLayout {
                visible: root.compact
                Layout.fillWidth: true
                spacing: Kirigami.Units.smallSpacing * 2
                SectionTitle { theme: root.ky; text: i18n("App") }
                Card {
                    theme: root.ky
                    padding: 0
                    Repeater {
                        model: root.compact ? root.appActions : []
                        delegate: ActionRow {
                            required property var modelData
                            theme: root.ky
                            action: modelData
                            visible: modelData.visible
                        }
                    }
                }
                Controls.Label {
                    Layout.fillWidth: true
                    wrapMode: Text.WordWrap
                    font.pixelSize: theme.typeMeta
                    color: theme.ink
                    text: i18n("%1 keeps syncing after you close this window. Open it again to come back here.", brandName)
                }
            }

            // The suite's legal footer: the hosted service's links right above the operator line.
            ColumnLayout {
                Layout.fillWidth: true
                spacing: 0
                RowLayout {
                    visible: legal.eula !== ""
                    Layout.alignment: Qt.AlignHCenter
                    spacing: 0
                    LegalLink { theme: root.ky; text: i18n("EULA"); url: legal.eula }
                    Controls.Label { text: "·"; font.pixelSize: theme.typeMeta; color: theme.ink; Accessible.ignored: true }
                    LegalLink { theme: root.ky; text: i18n("Privacy Policy"); url: legal.privacy }
                }
                Controls.Label {
                    Layout.fillWidth: true
                    horizontalAlignment: Text.AlignHCenter
                    wrapMode: Text.WordWrap
                    text: legal.line
                    textFormat: Text.PlainText
                    font.pixelSize: theme.typeMeta
                    color: theme.ink
                }
            }
        }
    }

    // A section's sentence-case title, at ky-ui's section size.
    component SectionTitle: Controls.Label {
        required property QtObject theme
        Layout.fillWidth: true
        font.pixelSize: theme.typeSection
        font.weight: Font.DemiBold
        color: theme.inkStrong
    }
    // A form field's label, above the field.
    component FieldLabel: Controls.Label {
        required property QtObject theme
        Layout.fillWidth: true
        Layout.bottomMargin: Kirigami.Units.smallSpacing * 1.5
        font.pixelSize: theme.typeNav
        font.weight: Font.DemiBold
        color: theme.inkStrong
    }
    // A group's buttons: side by side, stacked in a compact window.
    component ButtonRow: GridLayout {
        Layout.fillWidth: root.compact
        columns: root.compact ? 1 : -1
        columnSpacing: Kirigami.Units.smallSpacing * 2
        rowSpacing: 8
    }
    // An action as a touch row; a checkable one says On or Off.
    component ActionRow: Controls.AbstractButton {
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
    // A link of the legal footer.
    component LegalLink: Controls.AbstractButton {
        id: link
        required property QtObject theme
        property string url
        implicitHeight: theme.compact ? 44 : 28
        leftPadding: 10
        rightPadding: 10
        Accessible.role: Accessible.Link
        Accessible.name: text
        onClicked: Qt.openUrlExternally(url)
        contentItem: Controls.Label {
            text: link.text
            verticalAlignment: Text.AlignVCenter
            font.pixelSize: link.theme.typeMeta
            font.underline: true
            color: link.theme.ink
        }
        background: Rectangle {
            radius: link.theme.controlRadius
            color: "transparent"
            border.width: link.visualFocus ? 2 : 0
            border.color: link.theme.accent
        }
        HoverHandler { cursorShape: Qt.PointingHandCursor }
    }
    // A 1px line between rows.
    component Hairline: Rectangle {
        required property QtObject theme
        width: parent ? parent.width : 0
        implicitHeight: 1
        color: theme.line
    }
    // A flat card: the panel, a 1px line and ky-ui's radius, no shadow.
    component Card: Rectangle {
        required property QtObject theme
        default property alias content: column.data
        property int padding: theme.compact ? 16 : Kirigami.Units.gridUnit * 1.5
        Layout.fillWidth: true
        implicitHeight: column.implicitHeight + 2 * padding
        color: theme.panel
        radius: theme.radius
        border.width: 1
        border.color: theme.line
        ColumnLayout {
            id: column
            anchors.fill: parent
            anchors.margins: parent.padding
            spacing: 0
        }
    }

    AppearanceDialog {
        id: appearanceDialog
        theme: root.ky
    }

    KyDialog {
        id: unlinkDialog
        theme: root.ky
        title: i18n("Unlink this computer?")
        onOpened: removeFiles.checked = false // removing files is chosen afresh each time
        buttons: [
            KyButton {
                theme: root.ky
                kind: "danger"
                text: i18n("Unlink")
                onClicked: {
                    Core.unlink(removeFiles.checked)
                    unlinkDialog.close()
                }
            },
            KyButton {
                theme: root.ky
                text: i18n("Cancel")
                onClicked: unlinkDialog.close()
            }
        ]
        Controls.Label {
            Layout.fillWidth: true
            wrapMode: Text.WordWrap
            font.pixelSize: theme.typeBody
            color: theme.inkStrong
            text: i18n("%1 stops syncing and this computer is revoked on the server.", brandName)
        }
        RowLayout {
            Layout.fillWidth: true
            Layout.topMargin: 12
            spacing: Kirigami.Units.smallSpacing * 2
            KyCheckBox {
                id: removeFiles
                theme: root.ky
                Layout.minimumHeight: theme.controlHeight
                Accessible.name: removeFilesLabel.text
            }
            Controls.Label {
                id: removeFilesLabel
                Layout.fillWidth: true
                wrapMode: Text.WordWrap
                font.pixelSize: theme.typeBody
                color: theme.inkStrong
                text: i18n("Also remove %1 files from this computer (unuploaded edits are kept in Unsynced)", brandName)
                TapHandler { onTapped: removeFiles.toggle() }
            }
        }
    }
}
