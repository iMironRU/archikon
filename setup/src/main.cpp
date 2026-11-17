// ArchikonSetup — мастер установки и удаления Архикона (docs/installer.md).
//
//   ArchikonSetup.exe                 мастер установки (6 шагов)
//   ArchikonSetup.exe /uninstall      удаление (данные сохраняются)
//   ArchikonSetup.exe /check          проверка установленного
//   ArchikonSetup.exe /quiet [/dir <каталог>]   без окон (итог — код возврата)
//
// Код возврата: 0 — успешно, 1 — есть ошибки/отменено, 2 — неверные ключи.
// Логика учётки/прав/службы — в archikon.ps1; мастер её только вызывает (docs/installer.md §5).
#include "setup.h"

#include <windows.h>
#include <shellapi.h>

#include <cwctype>
#include <string>

using namespace setup;

namespace {

struct Args {
    bool uninstall = false;
    bool check = false;
    bool quiet = false;
    std::wstring dir;
    bool bad = false;
};

Args parseArgs() {
    Args a;
    int argc = 0;
    LPWSTR* argv = CommandLineToArgvW(GetCommandLineW(), &argc);
    for (int i = 1; i < argc; ++i) {
        std::wstring s = argv[i];
        for (auto& c : s) c = static_cast<wchar_t>(towlower(c));
        if (!s.empty() && s[0] == L'-') s[0] = L'/';
        if (s == L"/uninstall") a.uninstall = true;
        else if (s == L"/check") a.check = true;
        else if (s == L"/quiet") a.quiet = true;
        else if (s == L"/dir" && i + 1 < argc) a.dir = argv[++i];
        else a.bad = true;
    }
    LocalFree(argv);
    return a;
}

int doInstall(const Args& a) {
    WizardOptions o;
    if (!a.dir.empty()) o.dir = a.dir;
    if (a.quiet) return performInstall(o) ? 0 : 1;
    return RunInstallWizard(o);
}

int doUninstall(const Args& a) {
    std::wstring dir, ver;
    if (!findInstalled(dir, ver)) {
        if (!a.quiet)
            MessageBoxW(nullptr, L"Архикон не установлен.", L"Архикон", MB_OK | MB_ICONINFORMATION);
        return 1;
    }
    if (!a.quiet) {
        std::wstring msg = L"Удалить Архикон из " + dir + L"?\nДанные (состояние) сохраняются.";
        if (MessageBoxW(nullptr, msg.c_str(), L"Архикон — удаление",
                        MB_YESNO | MB_ICONQUESTION) != IDYES)
            return 1;
    }
    std::wstring out;
    int code = runPs1(dir + L"\\archikon.ps1", L"uninstall -Yes", out);
    if (code != 0) {
        if (!a.quiet) MessageBoxW(nullptr, out.c_str(), L"Архикон", MB_OK | MB_ICONERROR);
        return 1;
    }
    removeUninstallEntry();
    if (!a.quiet) MessageBoxW(nullptr, L"Удалено.", L"Архикон", MB_OK | MB_ICONINFORMATION);
    return 0;
}

int doCheck(const Args& a) {
    std::wstring dir, ver;
    bool found = findInstalled(dir, ver);
    if (!a.quiet) {
        std::wstring msg = found ? L"Установлено: " + ver + L"\nКаталог: " + dir
                                 : L"Не установлено.";
        MessageBoxW(nullptr, msg.c_str(), L"Архикон", MB_OK | MB_ICONINFORMATION);
    }
    return found ? 0 : 1;
}

}  // namespace

int WINAPI wWinMain(HINSTANCE, HINSTANCE, LPWSTR, int) {
    Args a = parseArgs();
    if (a.bad) return 2;
    if (a.uninstall) return doUninstall(a);
    if (a.check) return doCheck(a);
    return doInstall(a);
}
