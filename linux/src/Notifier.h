#pragma once

#include <QObject>

// Says on the desktop that the core has a warning. It may appear on a locked screen, so it never
// says which files or workspaces: the window does. One at a time, and it goes when its account is
// no longer the selected one, which the tray's own messages cannot.
class Notifier : public QObject
{
    Q_OBJECT
public:
    using QObject::QObject;
    void attention(); // takes no text on purpose
    void clear();

private:
    uint m_shown = 0; // the server's ID; 0 is none
    int m_cleared = 0; // counts clears: a notification shown before one is closed on arrival
    int m_asked = -1; // m_cleared when the unanswered request was sent
};
