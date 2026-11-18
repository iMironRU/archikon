#include "setup.h"

#include <windows.h>

namespace setup {

namespace {

const wchar_t* const kUninstallKey =
    L"Software\\Microsoft\\Windows\\CurrentVersion\\Uninstall\\Archikon";
const wchar_t* const kResourceExe = L"ARCHIKOND_EXE";
const wchar_t* const kResourcePs1 = L"ARCHIKON_PS1";

// Записать ресурс RCDATA по имени в файл path.
bool writeResource(const wchar_t* name, const std::wstring& path, std::wstring& error) {
    HRSRC r = FindResourceW(nullptr, name, RT_RCDATA);
    if (!r) {
        error = L"нет ресурса " + std::wstring(name);
        return false;
    }
    HGLOBAL g = LoadResource(nullptr, r);
    if (!g) {
        error = L"не загрузить ресурс " + std::wstring(name);
        return false;
    }
    const void* data = LockResource(g);
    DWORD size = SizeofResource(nullptr, r);
    if (!data || !size) {
        error = L"пустой ресурс " + std::wstring(name);
        return false;
    }
    HANDLE f = CreateFileW(path.c_str(), GENERIC_WRITE, 0, nullptr, CREATE_ALWAYS,
                           FILE_ATTRIBUTE_NORMAL, nullptr);
    if (f == INVALID_HANDLE_VALUE) {
        error = L"не создать файл " + path;
        return false;
    }
    DWORD written = 0;
    BOOL ok = WriteFile(f, data, size, &written, nullptr);
    CloseHandle(f);
    if (!ok || written != size) {
        error = L"не записать файл " + path;
        return false;
    }
    return true;
}

// UTF-8 (что отдал powershell с [Console]::OutputEncoding=UTF8) → UTF-16.
std::wstring utf8ToWide(const std::string& s) {
    if (s.empty()) return L"";
    int n = MultiByteToWideChar(CP_UTF8, 0, s.data(), static_cast<int>(s.size()), nullptr, 0);
    std::wstring out(n, L'\0');
    MultiByteToWideChar(CP_UTF8, 0, s.data(), static_cast<int>(s.size()), &out[0], n);
    return out;
}

}  // namespace

bool extractPayload(const std::wstring& dir, std::wstring& error) {
    if (!makeDirs(dir)) {
        error = L"не создать каталог " + dir;
        return false;
    }
    if (!writeResource(kResourceExe, dir + L"\\archikond.exe", error)) return false;
    if (!writeResource(kResourcePs1, dir + L"\\archikon.ps1", error)) return false;
    return true;
}

int runPs1(const std::wstring& script, const std::wstring& args, std::wstring& output) {
    // Принудительно UTF-8, чтобы кириллица из archikon.ps1 пришла в UTF-8, а не в OEM.
    std::wstring cmd = L"powershell.exe -NoProfile -ExecutionPolicy Bypass -Command \""
                       L"[Console]::OutputEncoding=[System.Text.Encoding]::UTF8; & '" +
                       script + L"' " + args + L"\"";
    SECURITY_ATTRIBUTES sa = {sizeof(sa), nullptr, TRUE};
    HANDLE r, w;
    if (!CreatePipe(&r, &w, &sa, 0)) return -1;
    STARTUPINFOW si = {sizeof(si)};
    si.dwFlags = STARTF_USESTDHANDLES;
    si.hStdOutput = w;
    si.hStdError = w;
    PROCESS_INFORMATION pi = {};
    BOOL ok = CreateProcessW(nullptr, &cmd[0], nullptr, nullptr, TRUE, CREATE_NO_WINDOW, nullptr,
                             nullptr, &si, &pi);
    CloseHandle(w);
    if (!ok) {
        CloseHandle(r);
        return -1;
    }
    std::string raw;
    char buf[4096];
    DWORD read = 0;
    while (ReadFile(r, buf, sizeof(buf), &read, nullptr) && read > 0) {
        raw.append(buf, read);
    }
    CloseHandle(r);
    WaitForSingleObject(pi.hProcess, INFINITE);
    DWORD code = 0;
    GetExitCodeProcess(pi.hProcess, &code);
    CloseHandle(pi.hProcess);
    CloseHandle(pi.hThread);
    output = utf8ToWide(raw);
    return static_cast<int>(code);
}

bool writeUninstallEntry(const std::wstring& dir, std::wstring& error) {
    HKEY key = nullptr;
    LONG rc = RegCreateKeyExW(HKEY_LOCAL_MACHINE, kUninstallKey, 0, nullptr, 0, KEY_WRITE, nullptr,
                              &key, nullptr);
    if (rc != ERROR_SUCCESS) {
        error = L"не открыть ключ реестра Uninstall";
        return false;
    }
    std::wstring exe = dir + L"\\ArchikonSetup.exe";
    std::wstring uninstall = L"\"" + exe + L"\" /uninstall";
    const std::wstring display = L"Архикон";
    const std::wstring ver = version();
    const std::wstring pub = L"iMiron";
    RegSetValueExW(key, L"DisplayName", 0, REG_SZ, (const BYTE*)display.c_str(),
                   (DWORD)((display.size() + 1) * sizeof(wchar_t)));
    RegSetValueExW(key, L"DisplayVersion", 0, REG_SZ, (const BYTE*)ver.c_str(),
                   (DWORD)((ver.size() + 1) * sizeof(wchar_t)));
    RegSetValueExW(key, L"Publisher", 0, REG_SZ, (const BYTE*)pub.c_str(),
                   (DWORD)((pub.size() + 1) * sizeof(wchar_t)));
    RegSetValueExW(key, L"InstallLocation", 0, REG_SZ, (const BYTE*)dir.c_str(),
                   (DWORD)((dir.size() + 1) * sizeof(wchar_t)));
    RegSetValueExW(key, L"UninstallString", 0, REG_SZ, (const BYTE*)uninstall.c_str(),
                   (DWORD)((uninstall.size() + 1) * sizeof(wchar_t)));
    RegSetValueExW(key, L"QuietUninstallString", 0, REG_SZ, (const BYTE*)uninstall.c_str(),
                   (DWORD)((uninstall.size() + 1) * sizeof(wchar_t)));
    RegSetValueExW(key, L"DisplayIcon", 0, REG_SZ, (const BYTE*)exe.c_str(),
                   (DWORD)((exe.size() + 1) * sizeof(wchar_t)));
    // «Изменить» и «Исправить» — из «Установленных приложений».
    std::wstring modify = L"\"" + exe + L"\" /modify";
    std::wstring repair = L"\"" + exe + L"\" /repair";
    RegSetValueExW(key, L"ModifyPath", 0, REG_SZ, (const BYTE*)modify.c_str(),
                   (DWORD)((modify.size() + 1) * sizeof(wchar_t)));
    RegSetValueExW(key, L"RepairPath", 0, REG_SZ, (const BYTE*)repair.c_str(),
                   (DWORD)((repair.size() + 1) * sizeof(wchar_t)));
    RegCloseKey(key);
    return true;
}

void removeUninstallEntry() {
    RegDeleteTreeW(HKEY_LOCAL_MACHINE, kUninstallKey);
}

bool findInstalled(std::wstring& dir, std::wstring& ver) {
    HKEY key = nullptr;
    if (RegOpenKeyExW(HKEY_LOCAL_MACHINE, kUninstallKey, 0, KEY_READ, &key) != ERROR_SUCCESS) {
        return false;
    }
    wchar_t buf[1024];
    DWORD n = sizeof(buf);
    bool found = false;
    if (RegQueryValueExW(key, L"InstallLocation", nullptr, nullptr, (BYTE*)buf, &n) ==
        ERROR_SUCCESS) {
        dir = buf;
        found = true;
    }
    n = sizeof(buf);
    if (RegQueryValueExW(key, L"DisplayVersion", nullptr, nullptr, (BYTE*)buf, &n) ==
        ERROR_SUCCESS) {
        ver = buf;
    }
    RegCloseKey(key);
    return found;
}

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

bool performInstall(WizardOptions& o) {
    if (o.dir.empty()) o.dir = defaultInstallDir();
    std::wstring error;
    if (!extractPayload(o.dir, error)) {
        o.output = error;
        return false;
    }
    std::wstring args;
    switch (o.account) {
    case AccountMode::Create:
        args = L"install -ServiceAccount " + o.accountName + L" -CreateAccount";
        if (!o.accountPassword.empty()) args += L" -ServicePassword \"" + o.accountPassword + L"\"";
        break;
    case AccountMode::Existing:
        args = L"install -ServiceAccount " + o.accountName + L" -ServicePassword \"" +
               o.accountPassword + L"\"";
        break;
    case AccountMode::LocalSystem:
        args = L"install -LocalSystem";
        break;
    }
    if (!o.scanDirs.empty()) args += L" -ScanDirs \"" + o.scanDirs + L"\"";
    if (!o.srvinfo) args += L" -NoSrvinfo";
    args += o.lan ? L" -Access lan" : L" -Access local";
    if (o.reconfigure) args += L" -Reconfigure";
    args += L" -Yes";
    int code = runPs1(o.dir + L"\\archikon.ps1", args, o.output);
    if (code != 0) {
        o.output += L"\r\n\r\nКод возврата: " + std::to_wstring(code);
        return false;
    }
    if (!copySelf(o.dir, error)) {
        o.output += L"\r\n" + error;
        return false;
    }
    if (!writeUninstallEntry(o.dir, error)) {
        o.output += L"\r\n" + error;
        return false;
    }
    return true;
}

}  // namespace setup
