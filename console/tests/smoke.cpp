// Дымовая проверка слоя данных оснастки без MMC.
//
// MMC в удалённой сессии не поднять, а проверить надо именно то, что оснастка
// показывает в списках: сводку, базы, алерты. Этот тест вызывает те же
// LoadSummary/LoadBases/LoadAlerts, что и оснастка, и печатает результат.
//
//   ArchikonSnapinSmoke.exe            — сводка, базы, алерты
//   ArchikonSnapinSmoke.exe bases      — только базы
//
// Код выхода 0 — данные получены, 1 — ошибка (текст ошибки печатается).

#include <windows.h>

#include <cstdio>
#include <string>
#include <vector>

#include "api.h"

namespace {

void Print(const std::wstring& text) {
    // Вывод в UTF-8: консоль Windows иначе покажет ромбики.
    int len = WideCharToMultiByte(CP_UTF8, 0, text.data(), static_cast<int>(text.size()), nullptr, 0, nullptr, nullptr);
    if (len <= 0) return;
    std::string utf8(static_cast<size_t>(len), '\0');
    WideCharToMultiByte(CP_UTF8, 0, text.data(), static_cast<int>(text.size()), &utf8[0], len, nullptr, nullptr);
    std::fwrite(utf8.data(), 1, utf8.size(), stdout);
    std::fwrite("\n", 1, 1, stdout);
}

int Fail(const std::wstring& error) {
    Print(L"ОШИБКА: " + error);
    return 1;
}

} // namespace

int wmain(int argc, wchar_t** argv) {
    SetConsoleOutputCP(CP_UTF8);
    ark::Api api;
    if (!api.has_console()) return Fail(L"не найден archikon.exe");

    const bool only_bases = argc > 1 && std::wstring(argv[1]) == L"bases";

    if (!only_bases) {
        ark::Summary summary;
        std::wstring error;
        if (!ark::LoadSummary(api, summary, &error)) return Fail(error);
        Print(L"Сводка:");
        Print(L"  версия:            " + summary.version);
        Print(L"  режим:             " + summary.mode);
        Print(L"  панель:            " + summary.listen + L" (" + summary.access + L")");
        Print(L"  баз под защитой:   " + std::to_wstring(summary.protected_count) + L" из " +
              std::to_wstring(summary.total_count));
        Print(L"  алертов:           " + std::to_wstring(summary.alerts));
        Print(L"  хранилища:         " + summary.storage);
    }

    std::vector<ark::BaseRow> bases;
    std::wstring error;
    if (!ark::LoadBases(api, bases, &error)) return Fail(error);
    Print(L"\nБазы (" + std::to_wstring(bases.size()) + L"):");
    for (size_t i = 0; i < bases.size() && i < 5; ++i) {
        Print(L"  " + bases[i].name + L" | " + bases[i].status + L" | " + bases[i].config + L" | " +
              bases[i].coordinate);
    }

    if (only_bases) return 0;

    std::vector<ark::AlertRow> alerts;
    if (!ark::LoadAlerts(api, alerts, &error)) return Fail(error);
    Print(L"\nАлерты (" + std::to_wstring(alerts.size()) + L"):");
    for (size_t i = 0; i < alerts.size() && i < 5; ++i) {
        Print(L"  " + alerts[i].severity + L" | " + alerts[i].base_name + L" | " + alerts[i].what);
    }

    std::vector<ark::PointRow> points;
    if (!ark::LoadPoints(api, L"", points, &error)) return Fail(error);
    Print(L"\nТочки (" + std::to_wstring(points.size()) + L"):");
    for (size_t i = 0; i < points.size() && i < 5; ++i) {
        Print(L"  " + points[i].base_name + L" | " + points[i].when + L" | " + points[i].verified);
    }

    return 0;
}
