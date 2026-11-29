// Слой данных оснастки: запускает archikon.exe и разбирает его JSON.
//
// Почему через консоль, а не напрямую HTTP: логика «что значит состояние базы»
// уже живёт в CLI (internal/cli), и дублировать её в C++ значило бы получить две
// правды. Оснастка — оболочка; ядро одно (issue #39).
#pragma once

#include <string>
#include <vector>

#include "json.h"

namespace ark {

// Result — итог запуска консоли.
struct Result {
    bool ok = false;
    int exit_code = -1;
    std::string out;      // stdout (UTF-8)
    std::string err;      // stderr (UTF-8, для человека)
    std::wstring error;   // текст ошибки для показа в оснастке
};

// ConsolePath — где лежит archikon.exe: рядом с оснасткой, затем PATH.
std::wstring ConsolePath();

// Api — клиент к консоли: адрес и токен берутся из настроек CLI.
class Api {
public:
    Api();

    // Запрос команды CLI с --json. Возвращает разобранный JSON.
    JsonValue Call(const std::vector<std::wstring>& args, std::wstring* error);

    // Сырой вывод (для случаев, где нужен текст, а не JSON).
    Result Run(const std::vector<std::wstring>& args) const;

    bool has_console() const { return !console_.empty(); }
    std::wstring console_path() const { return console_; }

private:
    std::wstring console_;
};

// Backend — набор данных, который показывает оснастка.
struct Summary {
    std::wstring version;
    std::wstring mode;
    std::wstring listen;
    std::wstring access;
    int protected_count = 0;
    int total_count = 0;
    int alerts = 0;
    std::wstring storage;
};

struct BaseRow {
    std::wstring name;
    std::wstring status;
    std::wstring config;
    std::wstring size;
    std::wstring coordinate;
};

struct PointRow {
    std::wstring base_name;
    std::wstring when;
    std::wstring size;
    std::wstring verified;
    std::wstring snapshot;
};

struct AlertRow {
    std::wstring severity;
    std::wstring base_name;
    std::wstring what;
    std::wstring when;
};

struct TaskRow {
    std::wstring base_name;
    std::wstring result;
    std::wstring when;
    std::wstring detail;
};

// Загрузка данных. Ошибки не бросаем: оснастка обязана показать причину, а не
// упасть — иначе админ видит пустое дерево и не понимает, почему.
bool LoadSummary(Api& api, Summary& out, std::wstring* error);
bool LoadBases(Api& api, std::vector<BaseRow>& out, std::wstring* error);
bool LoadPoints(Api& api, const std::wstring& source, std::vector<PointRow>& out, std::wstring* error);
bool LoadAlerts(Api& api, std::vector<AlertRow>& out, std::wstring* error);
bool LoadTasks(Api& api, std::vector<TaskRow>& out, std::wstring* error);

// Действия (используют те же команды, что и человек в консоли).
bool BackupNow(Api& api, const std::wstring& base_name, std::wstring* error);
bool AckAllAlerts(Api& api, std::wstring* error);

} // namespace ark
