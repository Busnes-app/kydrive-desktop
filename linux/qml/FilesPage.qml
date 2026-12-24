import QtQuick
import QtQuick.Controls as Controls
import QtQuick.Layouts
import org.kde.kirigami as Kirigami

// The file browser: one folder of a workspace as it is on this device, each item with its sync
// state, and what can be done with it (Files = FileBrowser). Names come from the server and are
// always plain text.
Kirigami.ScrollablePage {
    id: page
    required property QtObject ky
    required property string workspaceName
    property string sort: "name" // name, newest or largest
    property var chosen: null // the item its menu, rename or delete dialog is about
    property var moving: null // the item being moved while the user picks a folder
    readonly property string folderName: Files.path === "" ? workspaceName : Files.path.split("/").pop()
    readonly property var workspaceStatus: (Core.status.Workspaces || []).find(w => w.ID === Files.workspace) || ({})
    readonly property bool syncing: Core.status.State === "syncing"
    readonly property var shown: {
        const wanted = search.text.trim().toLocaleLowerCase()
        const list = Files.entries.filter(e => e.Name.toLocaleLowerCase().includes(wanted))
        const by = {name: () => 0, newest: (a, b) => b.Modified - a.Modified, largest: (a, b) => b.Size - a.Size}[sort]
        // Folders first; the rest as sorted, then by name.
        return list.sort((a, b) => (b.Folder - a.Folder) || by(a, b) || a.Name.localeCompare(b.Name))
    }
    signal finished()

    title: folderName
    background: Rectangle { color: page.ky.bg }
    Component.onCompleted: ky.paint(Kirigami.Theme, () => ky.bg)
    leftPadding: Math.max(0, (width - 720) / 2)
    rightPadding: leftPadding
    topPadding: 0
    bottomPadding: 0
    globalToolBarStyle: Kirigami.ApplicationHeaderStyle.None

    function join(folder, name) { return folder === "" ? name : folder + "/" + name }
    function parentOf(path) { return path.includes("/") ? path.slice(0, path.lastIndexOf("/")) : "" }
    function enter(path) {
        search.clear()
        Files.open(Files.workspace, path)
    }
    function up() {
        if (Files.path === "")
            page.finished()
        else
            enter(parentOf(Files.path))
    }
    Shortcut { sequences: [StandardKey.Back]; onActivated: page.up() } // the phone's back gesture too

    // A size as the desktop writes it, and a day.
    function about(e) {
        const parts = [stateText(e)]
        if (!e.Folder)
            parts.push(Qt.locale().formattedDataSize(e.Size, 1, Locale.DataSizeTraditionalFormat))
        if (e.Modified > 0)
            parts.push(new Date(e.Modified * 1000).toLocaleDateString(Qt.locale(), Locale.ShortFormat))
        return parts.join(" · ")
    }
    function stateText(e) {
        switch (e.State) {
        case "synced": return i18n("Synced")
        case "download": return e.Folder ? i18n("Has files to download") : i18n("Waiting to download")
        case "waiting": return e.Folder ? i18n("Has changes to upload") : i18n("Waiting to upload")
        case "readonly": return e.Folder ? i18n("Has files that stay on this %1", deviceWord) : i18n("Stays on this %1: you can only read this workspace", deviceWord)
        case "refused": return e.Folder ? i18n("Has names that cannot sync") : i18n("Not synced: %1 does not accept this name", brandName)
        }
        return e.State
    }

    header: Controls.Control {
        padding: 0
        Component.onCompleted: page.ky.paint(Kirigami.Theme, () => page.ky.panel)
        background: Rectangle {
            color: page.ky.panel
            Hairline { theme: page.ky; anchors.bottom: parent.bottom }
        }
        contentItem: ColumnLayout {
            spacing: 0
            RowLayout {
                Layout.fillWidth: true
                Layout.leftMargin: 4
                Layout.rightMargin: 4
                spacing: 0
                IconButton {
                    theme: page.ky
                    icon.name: "go-previous-symbolic"
                    text: i18n("Back")
                    onClicked: page.up()
                }
                Controls.Label {
                    Layout.fillWidth: true
                    Layout.leftMargin: 4
                    text: page.folderName
                    textFormat: Text.PlainText
                    elide: Text.ElideMiddle
                    font.pixelSize: page.ky.typeSection
                    font.weight: Font.Bold
                    color: page.ky.inkStrong
                }
                Controls.BusyIndicator {
                    visible: Files.busy
                    running: visible
                    implicitWidth: 24
                    implicitHeight: 24
                }
                IconButton {
                    theme: page.ky
                    icon.name: "view-sort-symbolic"
                    text: i18n("Sort")
                    onClicked: sortDialog.open()
                }
                IconButton {
                    theme: page.ky
                    visible: !page.moving && !Files.readOnly
                    enabled: !Files.loading && Files.error === ""
                    icon.name: "list-add-symbolic"
                    text: i18n("Add files")
                    onClicked: Files.add()
                }
            }
            KyField {
                id: search
                theme: page.ky
                Layout.fillWidth: true
                Layout.leftMargin: 16
                Layout.rightMargin: 16
                Layout.bottomMargin: 8
                Accessible.name: i18n("Search this folder")
                placeholderText: i18n("Search this folder")
                inputMethodHints: Qt.ImhNoPredictiveText
            }
        }
    }

    // Moving: folders open as usual, and the item lands in the one in view.
    footer: Controls.Control {
        visible: page.moving !== null
        padding: 12
        Component.onCompleted: page.ky.paint(Kirigami.Theme, () => page.ky.panel)
        background: Rectangle {
            color: page.ky.panel
            Hairline { theme: page.ky }
        }
        contentItem: ColumnLayout {
            spacing: 8
            Controls.Label {
                Layout.fillWidth: true
                text: page.moving ? i18n("Open the folder to move “%1” to.", page.moving.Name) : ""
                textFormat: Text.PlainText
                wrapMode: Text.Wrap
                maximumLineCount: 2
                elide: Text.ElideRight
                font.pixelSize: page.ky.typeBody
                color: page.ky.inkStrong
            }
            RowLayout {
                spacing: 8
                KyButton {
                    theme: page.ky
                    kind: "primary"
                    text: i18n("Move here")
                    enabled: page.moving !== null && !Files.loading && !Files.busy && Files.error === "" && Files.path !== page.parentOf(page.moving.Path)
                             && !(Files.path + "/").startsWith(page.moving.Path + "/")
                    onClicked: {
                        Files.move(page.moving.Path, page.join(Files.path, page.moving.Name))
                        page.moving = null
                    }
                }
                KyButton {
                    theme: page.ky
                    text: i18n("Cancel")
                    onClicked: page.moving = null
                }
            }
        }
    }

    ListView {
        id: list
        model: page.shown
        // A new list after a pass stays where the user was reading.
        property real held: 0
        onModelChanged: { contentY = Math.min(held, Math.max(originY, contentHeight - height)); held = contentY }
        onMovementEnded: held = contentY
        Connections {
            target: Files
            function onFolderChanged() { list.held = 0 }
        }

        header: ColumnLayout {
            width: list.width
            spacing: 8
            component Notice: Banner {
                theme: page.ky
                Layout.leftMargin: 12
                Layout.rightMargin: 12
                Layout.topMargin: 12
            }
            Notice {
                kind: "danger"
                visible: Files.notice !== ""
                text: Files.notice
                KyButton { theme: page.ky; text: i18n("Close"); onClicked: Files.clearNotice() }
            }
            Notice {
                kind: "warning"
                visible: Core.status.State === "error"
                text: i18n("%1 is not syncing right now. You can keep working here; changes sync later.", brandName)
            }
            Notice {
                kind: "warning"
                visible: page.workspaceStatus.AccessCheck === true
                text: i18n("Access to %1 is being checked; syncing is paused and its files are kept.", page.workspaceName)
            }
            Notice {
                kind: "warning"
                visible: page.workspaceStatus.Encrypted === true
                text: i18n("%1 is encrypted, and this app cannot sync encrypted files yet. You can open its files here; nothing is sent or received.", page.workspaceName)
            }
            Notice {
                kind: "warning"
                visible: (page.workspaceStatus.HeldDeletes || 0) > 0
                text: i18n("Deleted items wait for you to confirm them on the main page.")
            }
            Notice {
                kind: "warning"
                visible: Core.status.Paused === true
                text: i18n("Syncing is paused. Changes upload once you resume it.")
            }
            Item { implicitHeight: 1 }
        }

        delegate: Controls.AbstractButton {
            id: row
            required property var modelData
            required property int index
            readonly property bool here: modelData.State !== "download" || modelData.Folder
            width: list.width
            implicitHeight: Math.max(60, words.implicitHeight + 16)
            leftPadding: 16
            rightPadding: 4
            enabled: here && !(page.moving && (!modelData.Folder || modelData.Path === page.moving.Path))
            Accessible.role: Accessible.ListItem
            Accessible.name: modelData.Name + ", " + page.about(modelData)
            onClicked: modelData.Folder ? page.enter(modelData.Path) : Files.openFile(modelData.Path)
            background: Rectangle {
                color: row.down || row.hovered ? Qt.tint(page.ky.panel, Qt.alpha(page.ky.inkStrong, 0.06)) : page.ky.panel
                border.width: row.visualFocus ? 2 : 0
                border.color: page.ky.accent
                Hairline { theme: page.ky; anchors.bottom: parent.bottom }
            }
            contentItem: RowLayout {
                spacing: 12
                opacity: row.enabled ? 1 : 0.6
                Kirigami.Icon {
                    implicitWidth: 24
                    implicitHeight: 24
                    source: row.modelData.Folder ? "folder-symbolic" : "text-x-generic-symbolic"
                    isMask: true
                    color: row.modelData.Folder ? page.ky.accent : page.ky.ink
                }
                ColumnLayout {
                    id: words
                    Layout.fillWidth: true
                    spacing: 2
                    Controls.Label {
                        Layout.fillWidth: true
                        text: row.modelData.Name
                        textFormat: Text.PlainText
                        wrapMode: Text.Wrap
                        maximumLineCount: 3
                        elide: Text.ElideRight
                        font.pixelSize: page.ky.typeBody
                        color: page.ky.inkStrong
                    }
                    Controls.Label {
                        Layout.fillWidth: true
                        text: page.about(row.modelData)
                        textFormat: Text.PlainText
                        wrapMode: Text.Wrap
                        font.pixelSize: page.ky.typeMeta
                        color: page.ky.ink
                    }
                }
                IconButton {
                    theme: page.ky
                    visible: !page.moving && row.here && !(row.modelData.Folder && Files.readOnly)
                    icon.name: "view-more-symbolic"
                    text: i18n("Actions for %1", row.modelData.Name)
                    onClicked: { page.chosen = row.modelData; itemDialog.open() }
                }
            }
        }

        ColumnLayout {
            id: empty
            parent: list
            visible: list.count === 0
            anchors.centerIn: parent
            width: Math.min(parent.width - 48, 420)
            spacing: 12
            Controls.BusyIndicator {
                visible: Files.loading
                running: visible
                Layout.alignment: Qt.AlignHCenter
            }
            Controls.Label {
                Layout.fillWidth: true
                horizontalAlignment: Text.AlignHCenter
                wrapMode: Text.Wrap
                textFormat: Text.PlainText
                font.pixelSize: page.ky.typeBody
                color: Files.error !== "" ? page.ky.danger : page.ky.ink
                text: Files.loading ? i18n("Loading…")
                    : Files.error !== "" ? i18n("This folder cannot be shown: %1", Files.error)
                    : search.text !== "" ? i18n("Nothing here is named “%1”.", search.text)
                    : page.syncing ? i18n("Syncing. Files appear here as they download.")
                    : i18n("This folder is empty.")
            }
            KyButton {
                theme: page.ky
                visible: Files.error !== ""
                text: i18n("Try again")
                Layout.alignment: Qt.AlignHCenter
                onClicked: Files.reload()
            }
        }
    }

    KyDialog {
        id: sortDialog
        theme: page.ky
        title: i18n("Sort")
        KyRadio { theme: page.ky; text: i18n("Name"); checked: page.sort === "name"; onToggled: page.sort = "name" }
        KyRadio { theme: page.ky; text: i18n("Newest first"); checked: page.sort === "newest"; onToggled: page.sort = "newest" }
        KyRadio { theme: page.ky; text: i18n("Largest first"); checked: page.sort === "largest"; onToggled: page.sort = "largest" }
    }

    KyDialog {
        id: itemDialog
        theme: page.ky
        title: page.chosen ? page.chosen.Name : ""
        component Choice: ActionRow {
            theme: page.ky
            implicitHeight: 44 // five fit a phone on its side without scrolling
            leftPadding: 0
            rightPadding: 0
            signal picked()
            onClicked: { itemDialog.close(); picked() }
        }
        Choice { visible: page.chosen !== null && !page.chosen.Folder; text: i18n("Open"); icon.name: "document-open-symbolic"; onPicked: Files.openFile(page.chosen.Path) }
        Choice { visible: page.chosen !== null && !page.chosen.Folder; text: i18n("Share with another app…"); icon.name: "document-share-symbolic"; onPicked: Files.share(page.chosen.Path) }
        Choice { visible: !Files.readOnly; text: i18n("Rename…"); icon.name: "edit-rename-symbolic"; onPicked: renameDialog.open() }
        Choice { visible: !Files.readOnly; text: i18n("Move…"); icon.name: "edit-move-symbolic"; onPicked: { search.clear(); page.moving = page.chosen } }
        Choice { visible: !Files.readOnly; text: i18n("Delete…"); icon.name: "edit-delete-symbolic"; icon.color: page.ky.danger; onPicked: deleteDialog.open() }
    }

    KyDialog {
        id: renameDialog
        theme: page.ky
        title: i18n("Rename")
        readonly property bool ready: newName.text.trim() !== "" && page.chosen !== null && newName.text.trim() !== page.chosen.Name
        function rename() {
            if (!ready)
                return
            Files.move(page.chosen.Path, page.join(page.parentOf(page.chosen.Path), newName.text.trim()))
            close()
        }
        onOpened: {
            newName.text = page.chosen.Name
            newName.forceActiveFocus()
            // The name without its ending, as file managers do.
            const dot = page.chosen.Folder ? -1 : page.chosen.Name.lastIndexOf(".")
            newName.select(0, dot > 0 ? dot : page.chosen.Name.length)
        }
        buttons: [
            KyButton { theme: page.ky; kind: "primary"; text: i18n("Rename"); enabled: renameDialog.ready; onClicked: renameDialog.rename() },
            KyButton { theme: page.ky; text: i18n("Cancel"); onClicked: renameDialog.close() }
        ]
        KyField {
            id: newName
            theme: page.ky
            Layout.fillWidth: true
            Accessible.name: i18n("New name")
            inputMethodHints: Qt.ImhNoPredictiveText
            onAccepted: renameDialog.rename()
        }
    }

    KyDialog {
        id: deleteDialog
        theme: page.ky
        title: page.chosen && page.chosen.Folder ? i18n("Delete this folder?") : i18n("Delete this file?")
        buttons: [
            KyButton {
                theme: page.ky
                kind: "danger"
                text: i18n("Delete")
                onClicked: { Files.remove(page.chosen.Path); deleteDialog.close() }
            },
            KyButton { theme: page.ky; text: i18n("Cancel"); onClicked: deleteDialog.close() }
        ]
        Controls.Label {
            Layout.fillWidth: true
            wrapMode: Text.Wrap
            textFormat: Text.PlainText
            font.pixelSize: page.ky.typeBody
            color: page.ky.inkStrong
            text: page.chosen ? i18n("“%1” is removed from this %2 and moves to the trash on the server, for everyone in %3. Anything that never uploaded is kept in the Unsynced folder.", page.chosen.Name, deviceWord, page.workspaceName) : ""
        }
    }
}
