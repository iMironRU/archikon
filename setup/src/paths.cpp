#include "setup.h"

#include <windows.h>

namespace setup {

std::wstring version() {
    // ARCHIKON_VERSION приходит узким литералом из CMake (target_compile_definitions);
    // версия — ASCII, поэтому посимвольное расширение в wchar_t безопасно.
    std::string v(ARCHIKON_VERSION);
    return std::wstring(v.begin(), v.end());
}

std::wstring envVar(const wchar_t* name) {
    wchar_t buf[32768];
    DWORD n = GetEnvironmentVariableW(name, buf, 32768);
    return n ? std::wstring(buf, n) : std::wstring();
}

std::wstring defaultInstallDir() {
    std::wstring pf = envVar(L"ProgramFiles");
    if (pf.empty()) pf = L"C:\\Program Files";
    return pf + L"\\Archikon";
}

std::wstring machineDataDir() {
    std::wstring pd = envVar(L"ProgramData");
    if (pd.empty()) pd = L"C:\\ProgramData";
    return pd + L"\\Archikon";
}

std::wstring selfPath() {
    wchar_t buf[MAX_PATH];
    DWORD n = GetModuleFileNameW(nullptr, buf, MAX_PATH);
    return n ? std::wstring(buf, n) : std::wstring();
}

bool fileExists(const std::wstring& path) {
    DWORD a = GetFileAttributesW(path.c_str());
    return a != INVALID_FILE_ATTRIBUTES && !(a & FILE_ATTRIBUTE_DIRECTORY);
}

bool dirExists(const std::wstring& path) {
    DWORD a = GetFileAttributesW(path.c_str());
    return a != INVALID_FILE_ATTRIBUTES && (a & FILE_ATTRIBUTE_DIRECTORY);
}

bool makeDirs(const std::wstring& path) {
    if (dirExists(path)) return true;
    std::wstring cur;
    for (wchar_t c : path) {
        cur += c;
        if (c == L'\\' && !cur.empty()) {
            if (!dirExists(cur) && !CreateDirectoryW(cur.c_str(), nullptr)) {
                DWORD e = GetLastError();
                if (e != ERROR_ALREADY_EXISTS) return false;
            }
        }
    }
    if (!dirExists(path) && !CreateDirectoryW(path.c_str(), nullptr)) return false;
    return dirExists(path);
}

}  // namespace setup
