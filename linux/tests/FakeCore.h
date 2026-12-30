#pragma once

#include <QJsonArray>
#include <QJsonDocument>
#include <QJsonObject>
#include <QLocalServer>
#include <QLocalSocket>

// A stand-in for kydrive-sync: answers Core.Status, Core.Conflicts and Core.Activity, and
// holds Core.Link until Core.Status has been answered, so replies arrive out of order.
class FakeCore : public QObject
{
public:
    explicit FakeCore(const QString& path)
    {
        m_server.listen(path);
        connect(&m_server, &QLocalServer::newConnection, this, [this] {
            QLocalSocket* s = m_server.nextPendingConnection();
            connect(s, &QLocalSocket::readyRead, this, [this, s] {
                while (s->canReadLine())
                    answer(s, QJsonDocument::fromJson(s->readLine()).object());
            });
        });
    }
    QList<QString> methods;
    QList<QJsonObject> requests;
    QJsonArray accounts;
    QJsonObject addedAccount;
    QString addError;
    QJsonObject files; // Core.Files answers, by path
    QHash<QString, QString> errors; // by method
    bool answerFiles = true; // false leaves a folder loading until answerLate()
    void answerLate()
    {
        for (const auto& [socket, reply] : std::exchange(m_late, {}))
            socket->write(reply);
    }
    QString filePath; // Core.FilePath's answer
    QJsonValue writable = true; // and its Writable; undefined leaves it out

    // The parameters of the last call of a method.
    QJsonObject last(const QString& method) const
    {
        for (qsizetype i = requests.size() - 1; i >= 0; --i)
            if (requests[i][QStringLiteral("method")].toString() == method)
                return requests[i][QStringLiteral("params")].toArray().first().toObject();
        return {};
    }
    qint64 activityId = 7;
    qint64 activityCreated = 0;
    QString activityMessage = QStringLiteral("Lost access to Docs");
    QJsonObject status{{QStringLiteral("Linked"), true}, {QStringLiteral("State"), QStringLiteral("idle")}};
    QJsonArray workspaces;
    QJsonArray conflicts{QJsonObject{{QStringLiteral("Path"), QStringLiteral("a (conflict).txt")}}};

private:
    void answer(QLocalSocket* s, const QJsonObject& req)
    {
        const QString method = req[QStringLiteral("method")].toString();
        methods << method;
        requests << req;
        QJsonValue result;
        if (method == QStringLiteral("Core.Accounts"))
            result = accounts;
        else if (method == QStringLiteral("Core.AddAccount"))
            result = addedAccount;
        else if (method == QStringLiteral("Core.Status"))
            result = status;
        else if (method == QStringLiteral("Core.Conflicts"))
            result = conflicts;
        else if (method == QStringLiteral("Core.Workspaces"))
            result = workspaces;
        else if (method == QStringLiteral("Core.Activity"))
            result = QJsonArray{QJsonObject{{QStringLiteral("ID"), activityId}, {QStringLiteral("Created"), activityCreated}, {QStringLiteral("Level"), QStringLiteral("warn")}, {QStringLiteral("Message"), activityMessage}}};
        else if (method == QStringLiteral("Core.Files")) {
            result = files[req[QStringLiteral("params")].toArray().first().toObject()[QStringLiteral("Path")].toString()];
            if (!answerFiles) {
                m_late.append({s, QJsonDocument(QJsonObject{{QStringLiteral("id"), req[QStringLiteral("id")]}, {QStringLiteral("result"), result}, {QStringLiteral("error"), QJsonValue::Null}}).toJson(QJsonDocument::Compact) + '\n'});
                return;
            }
        } else if (method == QStringLiteral("Core.FilePath"))
            result = QJsonObject{{QStringLiteral("Path"), filePath}, {QStringLiteral("Writable"), writable}};
        else if (method == QStringLiteral("Core.Link")) {
            m_held = QJsonObject{{QStringLiteral("id"), req[QStringLiteral("id")]}, {QStringLiteral("result"), QJsonObject{}}, {QStringLiteral("error"), QJsonValue::Null}};
            return;
        }
        s->write(QJsonDocument(QJsonObject{{QStringLiteral("id"), req[QStringLiteral("id")]}, {QStringLiteral("result"), result}, {QStringLiteral("error"), method == QStringLiteral("Core.AddAccount") && !addError.isEmpty() ? QJsonValue(addError) : errors.contains(method) ? QJsonValue(errors[method]) : QJsonValue(QJsonValue::Null)}}).toJson(QJsonDocument::Compact) + '\n');
        if (!m_held.isEmpty() && method == QStringLiteral("Core.Status")) {
            s->write(QJsonDocument(m_held).toJson(QJsonDocument::Compact) + '\n');
            m_held = {};
        }
    }
    QLocalServer m_server;
    QJsonObject m_held;
    QList<std::pair<QLocalSocket*, QByteArray>> m_late;
};
