// ArchikonSetup — мастер установки и удаления Архикона (docs/installer.md).
//
//   ArchikonSetup.exe                 мастер установки
//   ArchikonSetup.exe /uninstall      удаление (данные сохраняются)
//   ArchikonSetup.exe /check          проверка установленного
//   ArchikonSetup.exe /quiet [/dir <каталог>]   без окон (итог — код возврата)
//
// Код возврата: 0 — успешно, 1 — есть ошибки, 2 — неверные ключи.
// Полный многошаговый мастер (docs/installer.md §3) — следующий шаг; здесь v1: подтвердить
// и поставить по умолчанию (учётка archkon), логика — в archikon.ps1.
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

// Копировать себя в dir\ArchikonSetup.exe — для «Удалить» из «Программ».
bool copySelf(const std::wstring& dir, std::wstring& error) {
    if (!makeDirs(dir)) {
        error = L"не создать каталог " + dir;
        return false;
    }
    std::wstring dst = dir + L"\\ArchikonSetup.exe";
    if (!CopyFileW(selfPath().c_str(), dst.c_str(), FALSE)) {
        DWORD e = GetLastError();
        if (e == ERROR_FILE_EXISTS || e == ERROR_ALREADY_EXISTS) return true;
        error = L"не скопировать установщик в " + dst;
        return false;
    }
    return true;
}

int doInstall(const Args& a) {
    std::wstring dir = a.dir.empty() ? defaultInstallDir() : a.dir;

    if (!a.quiet) {
        std::wstring msg = L"Архикон " + version() + L"\n\nКаталог: " + dir +
                           L"\n\nСлужба будет работать от отдельной учётки archkon"
                           L" (нужно для баз по сети; такую же учётку заведите на хосте СУБД).\n\nУстановить?";
        if (MessageBoxW(nullptr, msg.c_str(), L"Архикон — установка",
                        MB_YESNO | MB_ICONQUESTION) != IDYES)
            return 1;
    }

    std::wstring error;
    if (!extractPayload(dir, error)) {
        if (!a.quiet) MessageBoxW(nullptr, error.c_str(), L"Архикон", MB_OK | MB_ICONERROR);
        return 1;
    }

    // Логика учётки/прав/службы — в archikon.ps1 (docs/installer.md §5).
    std::wstring out;
    int code = runPs1(dir + L"\\archikon.ps1", L"install -ServiceAccount archkon -CreateAccount -Yes", out);
    if (code != 0) {
        std::wstring msg = L"Установка не завершилась (код " + std::to_wstring(code) + L")\n\n" + out;
        if (!a.quiet) MessageBoxW(nullptr, msg.c_str(), L"Архикон", MB_OK | MB_ICONERROR);
        return 1;
    }
    if (!copySelf(dir, error) || !writeUninstallEntry(dir, error)) {
        if (!a.quiet) MessageBoxW(nullptr, error.c_str(), L"Архикон", MB_OK | MB_ICONERROR);
        return 1;
    }
    if (!a.quiet) {
        MessageBoxW(nullptr, L"Установлено.\n\nОткройте http://127.0.0.1:8787 и задайте "
                             L"фразу шифрования и токен.",
                    L"Архикон", MB_OK | MB_ICONINFORMATION);
    }
    return 0;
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
