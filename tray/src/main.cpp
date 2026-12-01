// Трей «Архикон» — значок в области уведомлений рядом с часами (issue #39).
//
// Зачем: администратор Windows должен видеть состояние копий, не открывая ни
// панель, ни консоль. Значок показывает режим и число алертов, меню ведёт в
// панель и в оснастку MMC.
//
// Данные берём у консоли (archikon.exe --json): своя логика оценки состояния в
// трее недопустима — панель, консоль и оснастка должны говорить одно и то же.

#include <windows.h>
#include <shellapi.h>

#include <string>
#include <vector>

#include "api.h"

#pragma comment(lib, "shell32.lib")

namespace {

// Команды меню.
enum Command : UINT {
    kCmdOpenPanel = 1,
    kCmdOpenConsole,
    kCmdRefresh,
    kCmdUpdateProduct,
    kCmdAckAll,
    kCmdAutostart,
    kCmdExit,
};

const UINT kTrayMessage = WM_APP + 1;
const UINT_PTR kTimerPoll = 1;
const UINT kPollSeconds = 60;
const wchar_t* const kWindowClass = L"ArchikonTrayWindow";
const wchar_t* const kRunKey = L"Software\\Microsoft\\Windows\\CurrentVersion\\Run";
const wchar_t* const kRunValue = L"ArchikonTray";

HINSTANCE g_instance = nullptr;
NOTIFYICONDATAW g_icon{};
HWND g_window = nullptr;
UINT g_taskbarCreated = 0;    // после перезапуска explorer.exe значок надо вернуть
UINT g_lastAlerts = 0;
std::wstring g_lastMode;
bool g_haveState = false;
std::wstring g_tooltip = L"Архикон: проверяю…";
std::wstring g_panelUrl = L"http://127.0.0.1:8787/";
std::wstring g_summaryLine = L"Архикон";

// ── Журнал ────────────────────────────────────────────────────────────────
//
// Трей не должен падать молча: причина отказа видна в %ProgramData%\Archikon\tray.log.

void logLine(const std::wstring& text) {
    // Журнал держим в профиле пользователя: %ProgramData%\Archikon создан
    // установщиком под администратором, и обычный пользователь не может туда
    // писать — тогда о запуске трея не остаётся ни строки, и разбирать нечего.
    wchar_t dir[MAX_PATH] = {};
    if (GetEnvironmentVariableW(L"LOCALAPPDATA", dir, MAX_PATH) == 0 &&
        GetEnvironmentVariableW(L"ProgramData", dir, MAX_PATH) == 0) {
        return;
    }
    const std::wstring folder = std::wstring(dir) + L"\\Archikon";
    CreateDirectoryW(folder.c_str(), nullptr);
    const std::wstring path = folder + L"\\tray.log";
    HANDLE file = CreateFileW(path.c_str(), FILE_APPEND_DATA, FILE_SHARE_READ, nullptr, OPEN_ALWAYS,
                              FILE_ATTRIBUTE_NORMAL, nullptr);
    if (file == INVALID_HANDLE_VALUE) return;
    SYSTEMTIME st{};
    GetLocalTime(&st);
    wchar_t head[64];
    swprintf_s(head, L"%04d-%02d-%02d %02d:%02d:%02d ", st.wYear, st.wMonth, st.wDay, st.wHour, st.wMinute, st.wSecond);
    std::wstring line = std::wstring(head) + text + L"\r\n";
    const int len = WideCharToMultiByte(CP_UTF8, 0, line.c_str(), static_cast<int>(line.size()), nullptr, 0, nullptr,
                                        nullptr);
    if (len > 0) {
        std::string utf8(static_cast<size_t>(len), '\0');
        WideCharToMultiByte(CP_UTF8, 0, line.c_str(), static_cast<int>(line.size()), &utf8[0], len, nullptr, nullptr);
        DWORD written = 0;
        WriteFile(file, utf8.data(), static_cast<DWORD>(utf8.size()), &written, nullptr);
    }
    CloseHandle(file);
}

// ── Где лежит консоль и консоль MMC ───────────────────────────────────────

std::wstring installDir() {
    HKEY key = nullptr;
    if (RegOpenKeyExW(HKEY_LOCAL_MACHINE, L"SOFTWARE\\Archikon", 0, KEY_READ | KEY_WOW64_64KEY, &key) == ERROR_SUCCESS) {
        wchar_t buf[MAX_PATH] = {};
        DWORD size = sizeof(buf);
        DWORD type = 0;
        std::wstring result;
        if (RegQueryValueExW(key, L"InstallDir", nullptr, &type, reinterpret_cast<LPBYTE>(buf), &size) == ERROR_SUCCESS &&
            type == REG_SZ) {
            result = buf;
        }
        RegCloseKey(key);
        if (!result.empty()) return result;
    }
    wchar_t programFiles[MAX_PATH] = {};
    if (GetEnvironmentVariableW(L"ProgramFiles", programFiles, MAX_PATH) > 0) {
        return std::wstring(programFiles) + L"\\Archikon";
    }
    return L"";
}

// ── Значок и всплывающие сообщения ────────────────────────────────────────

HICON iconFor(bool alerts, bool ok) {
    const int res = ok ? (alerts ? 2 : 1) : 3;  // 1 — работает, 2 — алерты, 3 — нет связи
    return static_cast<HICON>(LoadImageW(g_instance, MAKEINTRESOURCEW(res), IMAGE_ICON,
                                         GetSystemMetrics(SM_CXSMICON), GetSystemMetrics(SM_CYSMICON), 0));
}

void applyIcon() {
    HICON icon = iconFor(g_haveState && g_lastAlerts > 0, g_haveState);
    g_icon.uFlags = NIF_ICON | NIF_MESSAGE | NIF_TIP;
    g_icon.hIcon = icon;
    wcsncpy_s(g_icon.szTip, g_tooltip.c_str(), _TRUNCATE);
    Shell_NotifyIconW(NIM_MODIFY, &g_icon);
}

void balloon(const wchar_t* title, const std::wstring& text, DWORD flags) {
    NOTIFYICONDATAW data = g_icon;
    data.uFlags = NIF_INFO;
    data.dwInfoFlags = flags;
    wcsncpy_s(data.szInfoTitle, title, _TRUNCATE);
    wcsncpy_s(data.szInfo, text.c_str(), _TRUNCATE);
    data.uTimeout = 10000;
    Shell_NotifyIconW(NIM_MODIFY, &data);
}

// ── Чтение состояния ──────────────────────────────────────────────────────

void refreshState() {
    ark::Api api;
    ark::Summary summary;
    std::wstring error;
    const bool ok = ark::LoadSummary(api, summary, &error);

    if (!ok) {
        // Служба не ответила — это не «всё хорошо», а повод показать серый значок.
        g_haveState = false;
        g_lastAlerts = 0;
        g_tooltip = L"Архикон: нет связи со службой";
        g_summaryLine = error.empty() ? L"Архикон: нет связи" : L"Архикон: " + error;
        applyIcon();
        return;
    }

    g_haveState = true;
    if (!summary.listen.empty()) {
        g_panelUrl = L"http://" + summary.listen + L"/";
        const std::wstring any = L"http://0.0.0.0:";
        if (g_panelUrl.rfind(any, 0) == 0) g_panelUrl = L"http://127.0.0.1:" + g_panelUrl.substr(any.size());
    }

    wchar_t line[256];
    swprintf_s(line, L"Архикон: %s · баз %d из %d · алертов %d", summary.mode.c_str(), summary.protected_count,
               summary.total_count, summary.alerts);
    g_summaryLine = line;

    // Подсказка значка ограничена 128 символами — длинное не влезет.
    swprintf_s(line, L"Архикон: %s · баз %d · алертов %d", summary.mode.c_str(), summary.protected_count,
               summary.alerts);
    g_tooltip = line;

    const bool wasLocked = !g_lastMode.empty() && g_lastMode != L"NORMAL";
    if (g_haveState && summary.mode != L"NORMAL" && (!wasLocked || g_lastMode != summary.mode)) {
        balloon(L"Архикон", L"Служба в режиме «" + summary.mode + L"»: копии не снимаются, пока не разблокируете.",
                NIIF_WARNING);
    }
    if (static_cast<UINT>(summary.alerts) > g_lastAlerts && g_lastAlerts > 0) {
        balloon(L"Архикон", L"Новые алерты: " + std::to_wstring(summary.alerts) + L". Открыть панель?",
                NIIF_INFO);
    }
    g_lastAlerts = static_cast<UINT>(summary.alerts);
    g_lastMode = summary.mode;
    applyIcon();
}

// ── Автозапуск ────────────────────────────────────────────────────────────

// Автозапуск смотрим в двух местах: установщик пишет общий ключ (HKLM), а
// переключатель в меню — там, куда пускают права.
bool runValuePresent(HKEY root) {
    HKEY key = nullptr;
    if (RegOpenKeyExW(root, kRunKey, 0, KEY_READ, &key) != ERROR_SUCCESS) return false;
    wchar_t buf[MAX_PATH * 2] = {};
    DWORD size = sizeof(buf);
    const bool present = RegQueryValueExW(key, kRunValue, nullptr, nullptr, reinterpret_cast<LPBYTE>(buf), &size) ==
                         ERROR_SUCCESS;
    RegCloseKey(key);
    return present;
}

bool autostartEnabled() { return runValuePresent(HKEY_LOCAL_MACHINE) || runValuePresent(HKEY_CURRENT_USER); }

bool autostartLegacy() {
    HKEY key = nullptr;
    if (RegOpenKeyExW(HKEY_CURRENT_USER, kRunKey, 0, KEY_READ, &key) != ERROR_SUCCESS) return false;
    wchar_t buf[MAX_PATH * 2] = {};
    DWORD size = sizeof(buf);
    const bool present = RegQueryValueExW(key, kRunValue, nullptr, nullptr, reinterpret_cast<LPBYTE>(buf), &size) ==
                         ERROR_SUCCESS;
    RegCloseKey(key);
    return present;
}

bool setAutostart(bool enabled) {
    // Общий ключ требует прав администратора; без них — ключ пользователя, и это
    // честно: значок будет только у него.
    HKEY root = HKEY_LOCAL_MACHINE;
    HKEY key = nullptr;
    if (RegCreateKeyExW(root, kRunKey, 0, nullptr, 0, KEY_WRITE, nullptr, &key, nullptr) != ERROR_SUCCESS) {
        root = HKEY_CURRENT_USER;
        if (RegCreateKeyExW(root, kRunKey, 0, nullptr, 0, KEY_WRITE, nullptr, &key, nullptr) != ERROR_SUCCESS) return false;
    }
    if (enabled) {
        wchar_t path[MAX_PATH] = {};
        GetModuleFileNameW(nullptr, path, MAX_PATH);
        const std::wstring quoted = L"\"" + std::wstring(path) + L"\"";
        RegSetValueExW(key, kRunValue, 0, REG_SZ, reinterpret_cast<const BYTE*>(quoted.c_str()),
                       static_cast<DWORD>((quoted.size() + 1) * sizeof(wchar_t)));
    } else {
        RegDeleteValueW(key, kRunValue);
    }
    RegCloseKey(key);
    return true;
}

// ── Меню ──────────────────────────────────────────────────────────────────

void showMenu() {
    HMENU menu = CreatePopupMenu();
    AppendMenuW(menu, MF_STRING | MF_GRAYED, 0, g_summaryLine.c_str());
    AppendMenuW(menu, MF_SEPARATOR, 0, nullptr);
    AppendMenuW(menu, MF_STRING, kCmdOpenPanel, L"Открыть панель");
    AppendMenuW(menu, MF_STRING, kCmdOpenConsole, L"Консоль MMC");
    AppendMenuW(menu, MF_STRING, kCmdRefresh, L"Обновить состояние");
    AppendMenuW(menu, MF_STRING, kCmdUpdateProduct, L"Обновить Архикон…");
    AppendMenuW(menu, MF_SEPARATOR, 0, nullptr);
    AppendMenuW(menu, MF_STRING, kCmdAutostart, autostartEnabled() ? L"Не запускать при входе" : L"Запускать при входе");
    AppendMenuW(menu, MF_SEPARATOR, 0, nullptr);
    AppendMenuW(menu, MF_STRING, kCmdExit, L"Выход");

    POINT cursor{};
    GetCursorPos(&cursor);
    SetForegroundWindow(g_window);  // без этого меню не закрывается по клику мимо
    const UINT command = TrackPopupMenu(menu, TPM_RETURNCMD | TPM_RIGHTBUTTON, cursor.x, cursor.y, 0, g_window, nullptr);
    DestroyMenu(menu);

    switch (command) {
    case kCmdOpenPanel:
        ShellExecuteW(nullptr, L"open", g_panelUrl.c_str(), nullptr, nullptr, SW_SHOWNORMAL);
        break;
    case kCmdOpenConsole: {
        const std::wstring dir = installDir();
        const std::wstring msc = dir.empty() ? L"" : dir + L"\\Archikon.msc";
        if (!msc.empty() && GetFileAttributesW(msc.c_str()) != INVALID_FILE_ATTRIBUTES) {
            ShellExecuteW(nullptr, L"open", L"mmc.exe", (L"\"" + msc + L"\"").c_str(), nullptr, SW_SHOWNORMAL);
        } else {
            ShellExecuteW(nullptr, L"open", L"mmc.exe", nullptr, nullptr, SW_SHOWNORMAL);
        }
        break;
    }
    case kCmdRefresh:
        refreshState();
        break;
    case kCmdUpdateProduct: {
        // Обновление программы — то, что оператор ждёт от слова «обновить»:
        // раньше пункт лишь перечитывал состояние, и это выглядело поломкой.
        wchar_t path[MAX_PATH] = {};
        GetModuleFileNameW(nullptr, path, MAX_PATH);
        std::wstring dir(path);
        const size_t cut = dir.find_last_of(L"\\");
        if (cut != std::wstring::npos) dir = dir.substr(0, cut);
        const std::wstring cmd = L"/k \"" + dir + L"\\update.cmd\"";
        ShellExecuteW(nullptr, L"open", L"cmd.exe", cmd.c_str(), nullptr, SW_SHOWNORMAL);
        break;
    }
    case kCmdAutostart: {
        // Общий ключ пишется только с правами администратора: без них «выключить»
        // молча не срабатывало и значок продолжал появляться.
        if (!setAutostart(!autostartEnabled())) {
            balloon(L"Архикон", L"Не хватает прав: автозапуск меняется администратором.", NIIF_WARNING);
        }
        break;
    }
    case kCmdExit:
        Shell_NotifyIconW(NIM_DELETE, &g_icon);
        DestroyWindow(g_window);
        break;
    default:
        break;
    }
}

// ── Окно сообщений ────────────────────────────────────────────────────────

LRESULT CALLBACK windowProc(HWND window, UINT message, WPARAM wparam, LPARAM lparam) {
    switch (message) {
    case kTrayMessage:
        if (lparam == WM_LBUTTONUP) {
            ShellExecuteW(nullptr, L"open", g_panelUrl.c_str(), nullptr, nullptr, SW_SHOWNORMAL);
        } else if (lparam == WM_RBUTTONUP) {
            showMenu();
        }
        return 0;
    case WM_TIMER:
        if (wparam == kTimerPoll) refreshState();
        return 0;
    case WM_COMMAND:
        return 0;
    case WM_DESTROY:
        PostQuitMessage(0);
        return 0;
    default:
        if (message == g_taskbarCreated && g_taskbarCreated != 0) {
            // Проводник перезапустился — значок надо добавить заново.
            Shell_NotifyIconW(NIM_ADD, &g_icon);
            applyIcon();
            return 0;
        }
        return DefWindowProcW(window, message, wparam, lparam);
    }
}

} // namespace

int WINAPI wWinMain(HINSTANCE instance, HINSTANCE, LPWSTR, int) {
    g_instance = instance;

    // Один экземпляр: второй трей только мешает.
    HANDLE single = CreateMutexW(nullptr, FALSE, L"ArchikonTrayMutex");
    if (single && GetLastError() == ERROR_ALREADY_EXISTS) return 0;

    SetProcessDpiAwarenessContext(DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2);

    WNDCLASSEXW wc{};
    wc.cbSize = sizeof(wc);
    wc.lpfnWndProc = windowProc;
    wc.hInstance = instance;
    wc.lpszClassName = kWindowClass;
    RegisterClassExW(&wc);

    g_window = CreateWindowExW(0, kWindowClass, L"Архикон", 0, 0, 0, 0, 0, HWND_MESSAGE, nullptr, instance, nullptr);
    if (!g_window) {
        logLine(L"не создать окно трея");
        return 1;
    }

    g_taskbarCreated = RegisterWindowMessageW(L"TaskbarCreated");

    g_icon.cbSize = sizeof(g_icon);
    g_icon.hWnd = g_window;
    g_icon.uID = 1;
    g_icon.uFlags = NIF_ICON | NIF_MESSAGE | NIF_TIP;
    g_icon.uCallbackMessage = kTrayMessage;
    g_icon.hIcon = iconFor(false, false);
    wcsncpy_s(g_icon.szTip, L"Архикон: проверяю…", _TRUNCATE);
    // При первом входе проводник может подниматься позже нас: несколько попыток,
    // иначе значок просто не появится до следующего входа.
    bool added = false;
    for (int attempt = 0; attempt < 10 && !added; ++attempt) {
        added = Shell_NotifyIconW(NIM_ADD, &g_icon) != FALSE;
        if (!added) Sleep(500);
    }
    if (!added) {
        logLine(L"не добавить значок в область уведомлений (нет панели задач)");
        return 1;
    }

    refreshState();
    SetTimer(g_window, kTimerPoll, kPollSeconds * 1000, nullptr);
    {
        wchar_t line[128];
        DWORD session = 0;
        ProcessIdToSessionId(GetCurrentProcessId(), &session);
        swprintf_s(line, L"трей запущен, сеанс %lu, автозапуск %s", session,
                   autostartEnabled() ? L"включён" : L"выключен");
        logLine(line);
    }

    MSG message{};
    while (GetMessageW(&message, nullptr, 0, 0) > 0) {
        TranslateMessage(&message);
        DispatchMessageW(&message);
    }

    Shell_NotifyIconW(NIM_DELETE, &g_icon);
    if (single) CloseHandle(single);
    return 0;
}
