#pragma once

#include <QList>
#include <QObject>

// The core's warnings as desktop notifications. The tray can show them but not take them back,
// and one names an account's files: they go when that account is no longer the selected one.
class Notifier : public QObject
{
    Q_OBJECT
public:
    using QObject::QObject;
    void show(const QString& title, const QString& body); // body is escaped markup
    void clear();

private:
    QList<uint> m_shown;
    int m_cleared = 0; // counts clears: a notification shown before one is closed on arrival
};
