import QtQuick

// A 1px line between rows.
Rectangle {
    required property QtObject theme
    width: parent ? parent.width : 0
    implicitHeight: 1
    color: theme.line
}
