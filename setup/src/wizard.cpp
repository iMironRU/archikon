#include "setup.h"

#include <windows.h>
#include <prsht.h>

#include <string>

// ID ресурсов — в sync с setup.rc.in (держать одинаковыми).
#define IDD_PAGE_WELCOME   100
#define IDD_PAGE_ACCOUNT   101
#define IDD_PAGE_SOURCES   102
#define IDD_PAGE_SUMMARY   103
#define IDD_PAGE_PROGRESS  104
#define IDD_PAGE_FINISH    105
#define IDC_DIR            200
#define IDC_ACCOUNT_CREATE 201
#define IDC_ACCOUNT_EXIST  202
#define IDC_ACCOUNT_LOCAL  203
#define IDC_ACCOUNT_NAME   204
#define IDC_ACCOUNT_PASS   205
#define IDC_SCANDIRS       206
#define IDC_SRVINFO        207
#define IDC_LAN            208
#define IDC_SUMMARY        209
#define IDC_OUTPUT         210
#define IDC_FINISH         211
#define IDD_PAGE_MAINTAIN  106
#define IDC_MAINT_MODIFY   212
#define IDC_MAINT_REPAIR   213
#define IDC_MAINT_REMOVE   214
#define IDC_MAINT_CLOSE    215
#define IDC_MAINT_TEXT     216

namespace setup {

namespace {

WizardOptions* g = nullptr;
bool g_success = false;
std::wstring g_maintVer;  // версия для диалога обслуживания

void setText(HWND d, int id, const std::wstring& s) { SetDlgItemTextW(d, id, s.c_str()); }

std::wstring getText(HWND d, int id) {
    wchar_t buf[8192] = {0};
    GetDlgItemTextW(d, id, buf, 8191);
    return buf;
}

// --- страница 1: каталог ---
INT_PTR CALLBACK welcomeProc(HWND d, UINT m, WPARAM, LPARAM l) {
    if (m == WM_INITDIALOG) {
        if (g->dir.empty()) g->dir = defaultInstallDir();
        setText(d, IDC_DIR, g->dir);
    } else if (m == WM_NOTIFY) {
        NMHDR* h = (NMHDR*)l;
        if (h->code == PSN_WIZNEXT) g->dir = getText(d, IDC_DIR);
        else if (h->code == PSN_SETACTIVE) PropSheet_SetWizButtons(GetParent(d), PSWIZB_NEXT);
    }
    return 0;
}

// --- страница 2: учётка службы ---
INT_PTR CALLBACK accountProc(HWND d, UINT m, WPARAM, LPARAM l) {
    if (m == WM_INITDIALOG) {
        CheckRadioButton(d, IDC_ACCOUNT_CREATE, IDC_ACCOUNT_LOCAL, IDC_ACCOUNT_CREATE);
        setText(d, IDC_ACCOUNT_NAME, g->accountName);
        setText(d, IDC_ACCOUNT_PASS, g->accountPassword);
    } else if (m == WM_NOTIFY) {
        NMHDR* h = (NMHDR*)l;
        if (h->code == PSN_WIZNEXT) {
            if (IsDlgButtonChecked(d, IDC_ACCOUNT_LOCAL) == BST_CHECKED)
                g->account = AccountMode::LocalSystem;
            else if (IsDlgButtonChecked(d, IDC_ACCOUNT_EXIST) == BST_CHECKED)
                g->account = AccountMode::Existing;
            else
                g->account = AccountMode::Create;
            g->accountName = getText(d, IDC_ACCOUNT_NAME);
            g->accountPassword = getText(d, IDC_ACCOUNT_PASS);
        } else if (h->code == PSN_SETACTIVE) {
            PropSheet_SetWizButtons(GetParent(d), PSWIZB_BACK | PSWIZB_NEXT);
        }
    }
    return 0;
}

// --- страница 3: что защищаем ---
INT_PTR CALLBACK sourcesProc(HWND d, UINT m, WPARAM, LPARAM l) {
    if (m == WM_INITDIALOG) {
        setText(d, IDC_SCANDIRS, g->scanDirs);
        CheckDlgButton(d, IDC_SRVINFO, g->srvinfo ? BST_CHECKED : BST_UNCHECKED);
        CheckDlgButton(d, IDC_LAN, g->lan ? BST_CHECKED : BST_UNCHECKED);
    } else if (m == WM_NOTIFY) {
        NMHDR* h = (NMHDR*)l;
        if (h->code == PSN_WIZNEXT) {
            g->scanDirs = getText(d, IDC_SCANDIRS);
            g->srvinfo = IsDlgButtonChecked(d, IDC_SRVINFO) == BST_CHECKED;
            g->lan = IsDlgButtonChecked(d, IDC_LAN) == BST_CHECKED;
        } else if (h->code == PSN_SETACTIVE) {
            PropSheet_SetWizButtons(GetParent(d), PSWIZB_BACK | PSWIZB_NEXT);
        }
    }
    return 0;
}

std::wstring summaryText() {
    std::wstring s;
    s += L"Каталог: " + g->dir + L"\r\n";
    switch (g->account) {
    case AccountMode::Create:
        s += L"Учётка службы: создать \"" + g->accountName + L"\" (пароль сгенерируется)\r\n";
        break;
    case AccountMode::Existing:
        s += L"Учётка службы: существующая \"" + g->accountName + L"\"\r\n";
        break;
    case AccountMode::LocalSystem:
        s += L"Учётка службы: LocalSystem (сетевые базы не откроются)\r\n";
        break;
    }
    if (!g->scanDirs.empty()) s += L"Каталоги файловых баз: " + g->scanDirs + L"\r\n";
    s += g->srvinfo ? L"Базы сервера 1С (srvinfo): да\r\n" : L"Базы сервера 1С (srvinfo): нет\r\n";
    s += g->lan ? L"Интерфейс: из сети (без TLS)\r\n" : L"Интерфейс: только с этой машины\r\n";
    s += L"\r\nНажмите «Далее», чтобы установить.";
    return s;
}

// --- страница 4: сводка ---
INT_PTR CALLBACK summaryProc(HWND d, UINT m, WPARAM, LPARAM l) {
    if (m == WM_NOTIFY) {
        NMHDR* h = (NMHDR*)l;
        if (h->code == PSN_SETACTIVE) {
            setText(d, IDC_SUMMARY, summaryText());
            PropSheet_SetWizButtons(GetParent(d), PSWIZB_BACK | PSWIZB_NEXT);
        } else if (h->code == PSN_WIZNEXT) {
            // Установка запускается при переходе со сводки, до показа страницы прогресса.
            g_success = performInstall(*g);
        }
    }
    return 0;
}

// --- страница 5: прогресс (вывод установки) ---
INT_PTR CALLBACK progressProc(HWND d, UINT m, WPARAM, LPARAM l) {
    if (m == WM_NOTIFY) {
        NMHDR* h = (NMHDR*)l;
        if (h->code == PSN_SETACTIVE) {
            setText(d, IDC_OUTPUT, g->output);
            PropSheet_SetWizButtons(GetParent(d), PSWIZB_BACK | PSWIZB_NEXT);
        }
    }
    return 0;
}

// --- страница 6: готово ---
INT_PTR CALLBACK finishProc(HWND d, UINT m, WPARAM, LPARAM l) {
    if (m == WM_NOTIFY) {
        NMHDR* h = (NMHDR*)l;
        if (h->code == PSN_SETACTIVE) {
            std::wstring t = g_success
                                 ? L"Установлено.\r\n\r\nОткройте http://127.0.0.1:8787 и задайте "
                                   L"фразу шифрования и токен."
                                 : L"Установка не завершилась. Нажмите «Назад» и посмотрите вывод.";
            setText(d, IDC_FINISH, t);
            PropSheet_SetWizButtons(GetParent(d), g_success ? PSWIZB_FINISH : PSWIZB_BACK);
        }
    }
    return 0;
}

}  // namespace

// --- диалог обслуживания ---
INT_PTR CALLBACK maintainProc(HWND d, UINT m, WPARAM w, LPARAM) {
    if (m == WM_INITDIALOG) {
        std::wstring t = L"Архикон уже установлен (версия " + g_maintVer +
                         L").\r\nВыберите действие.";
        SetDlgItemTextW(d, IDC_MAINT_TEXT, t.c_str());
    } else if (m == WM_COMMAND) {
        switch (LOWORD(w)) {
        case IDC_MAINT_MODIFY: EndDialog(d, 1); return TRUE;
        case IDC_MAINT_REPAIR: EndDialog(d, 2); return TRUE;
        case IDC_MAINT_REMOVE: EndDialog(d, 3); return TRUE;
        case IDC_MAINT_CLOSE:  EndDialog(d, 0); return TRUE;
        }
    }
    return 0;
}

int RunMaintenanceDialog(const std::wstring& dir, const std::wstring& ver) {
    (void)dir;
    g_maintVer = ver;
    return (int)DialogBoxParamW(GetModuleHandleW(nullptr), MAKEINTRESOURCEW(IDD_PAGE_MAINTAIN),
                                nullptr, maintainProc, 0);
}

int RunInstallWizard(WizardOptions& o) {
    g = &o;
    g_success = false;
    o.cancelled = false;

    PROPSHEETPAGE pages[6] = {};
    auto fill = [&](int i, int id, DLGPROC proc) {
        pages[i].dwSize = sizeof(PROPSHEETPAGE);
        pages[i].dwFlags = PSP_DEFAULT;
        pages[i].hInstance = GetModuleHandleW(nullptr);
        pages[i].pszTemplate = MAKEINTRESOURCEW(id);
        pages[i].pfnDlgProc = proc;
    };
    fill(0, IDD_PAGE_WELCOME, welcomeProc);
    fill(1, IDD_PAGE_ACCOUNT, accountProc);
    fill(2, IDD_PAGE_SOURCES, sourcesProc);
    fill(3, IDD_PAGE_SUMMARY, summaryProc);
    fill(4, IDD_PAGE_PROGRESS, progressProc);
    fill(5, IDD_PAGE_FINISH, finishProc);

    PROPSHEETHEADERW hdr = {};
    hdr.dwSize = sizeof(hdr);
    hdr.dwFlags = PSH_WIZARD97;
    hdr.hInstance = GetModuleHandleW(nullptr);
    hdr.pszCaption = L"Архикон";
    hdr.nPages = 6;
    hdr.nStartPage = 0;
    hdr.ppsp = pages;

    PropertySheetW(&hdr);
    return g_success ? 0 : 1;
}

}  // namespace setup
