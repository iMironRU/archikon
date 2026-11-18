// Мастер установки Архикона (docs/installer.md §3). UI-оболочка над archikon.ps1.
#pragma once

#include <string>

namespace setup {

enum class AccountMode { Create = 0, Existing = 1, LocalSystem = 2 };

struct WizardOptions {
    std::wstring dir = L"";                 // каталог установки; пусто — по умолчанию
    AccountMode account = AccountMode::Create;
    std::wstring accountName = L"archkon";  // для Create/Existing
    std::wstring accountPassword;           // для Existing — обязателен; для Create — можно пусто
    std::wstring scanDirs;                  // каталоги файловых баз через ';'
    bool srvinfo = true;                    // сканировать реестр кластера 1С
    bool lan = false;                       // интерфейс из сети (bind 0.0.0.0)
    bool cancelled = false;                 // мастер прерван
    bool reconfigure = false;               // переустановить поверх (сменить настройки)
    std::wstring output;                    // вывод установки
};

// Показывает мастера установки. Возвращает 0 — установлено, 1 — отменено или ошибка.
int RunInstallWizard(WizardOptions& o);

// Экран обслуживания (изменить/восстановить/удалить). Возвращает 0=закрыто,
// 1=изменить, 2=восстановить, 3=удалить.
int RunMaintenanceDialog(const std::wstring& dir, const std::wstring& ver);

}  // namespace setup
