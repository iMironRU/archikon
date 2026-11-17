// ArchikonSetup — установщик Архикона для Windows (docs/installer.md).
//
// Ставит с правами администратора: программу в Program Files\Archikon (демон archikond.exe и
// скрипт archikon.ps1), службу «Archikon» от выбранной учётки, состояние в ProgramData\Archikon.
// Регистрирует программу в «Установленных приложениях», умеет удалять (данные по умолчанию
// сохраняются). Вся логика учёток/прав/службы — в archikon.ps1, мастер её только вызывает.
#pragma once

#include <string>

#include "wizard.h"

#ifndef ARCHIKON_VERSION
#define ARCHIKON_VERSION "0.0.0-dev"
#endif

namespace setup {

std::wstring version();  // ARCHIKON_VERSION

// --- пути (paths.cpp) ---
std::wstring envVar(const wchar_t* name);
std::wstring defaultInstallDir();  // %ProgramFiles%\Archikon
std::wstring machineDataDir();     // %ProgramData%\Archikon
std::wstring selfPath();
bool fileExists(const std::wstring& path);
bool dirExists(const std::wstring& path);
bool makeDirs(const std::wstring& path);  // создаёт каталог (с родителями)

// --- установка (install.cpp) ---

// Извлекает полезную нагрузку (archikond.exe, archikon.ps1) из ресурсов в dir.
bool extractPayload(const std::wstring& dir, std::wstring& error);

// Выполняет archikon.ps1 с аргументами (PowerShell -ExecutionPolicy Bypass -NoProfile),
// возвращает код процесса и весь stdout+stderr. Пароль службы передаётся аргументом
// -ServicePassword (не сохраняется мастером).
int runPs1(const std::wstring& script, const std::wstring& args, std::wstring& output);

// Реестр «Установленные приложения» (HKLM\...\Uninstall\Archikon) — для удаления
// через «Программы» и для «Изменить»/«Восстановить».
bool writeUninstallEntry(const std::wstring& dir, std::wstring& error);
void removeUninstallEntry();
bool findInstalled(std::wstring& dir, std::wstring& ver);  // установлено ли (HKLM)

// Копировать свой exe в dir\ArchikonSetup.exe — для «Удалить» из «Программ».
bool copySelf(const std::wstring& dir, std::wstring& error);
// Полный цикл установки: извлечь нагрузку → archikon.ps1 install (параметры из o) →
// скопировать себя → реестр. Вывод — в o.output; false — ошибка.
bool performInstall(WizardOptions& o);

}  // namespace setup
