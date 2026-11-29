#include "api.h"

#include <windows.h>

#include <string>
#include <vector>

namespace ark {

namespace {

std::wstring Utf8ToWide(const std::string& in) {
    if (in.empty()) return L"";
    int len = MultiByteToWideChar(CP_UTF8, 0, in.data(), static_cast<int>(in.size()), nullptr, 0);
    if (len <= 0) return L"";
    std::wstring out(static_cast<size_t>(len), L'\0');
    MultiByteToWideChar(CP_UTF8, 0, in.data(), static_cast<int>(in.size()), &out[0], len);
    return out;
}

std::string WideToUtf8(const std::wstring& in) {
    if (in.empty()) return "";
    int len = WideCharToMultiByte(CP_UTF8, 0, in.data(), static_cast<int>(in.size()), nullptr, 0, nullptr, nullptr);
    if (len <= 0) return "";
    std::string out(static_cast<size_t>(len), '\0');
    WideCharToMultiByte(CP_UTF8, 0, in.data(), static_cast<int>(in.size()), &out[0], len, nullptr, nullptr);
    return out;
}

// Quote — аргумент командной строки в кавычках, как ждёт CreateProcess.
std::wstring Quote(const std::wstring& arg) {
    if (arg.find(L' ') == std::wstring::npos && arg.find(L'\t') == std::wstring::npos) return arg;
    std::wstring out = L"\"";
    for (wchar_t c : arg) {
        if (c == L'"') out += L'\\';
        out += c;
    }
    out += L'"';
    return out;
}

std::wstring ReadAll(HANDLE handle) {
    std::string data;
    char buf[4096];
    DWORD read = 0;
    while (ReadFile(handle, buf, sizeof(buf), &read, nullptr) && read > 0) {
        data.append(buf, read);
    }
    return Utf8ToWide(data);
}

} // namespace

// FromRegistry — каталог установки, который записал установщик.
std::wstring FromRegistry() {
    HKEY key = nullptr;
    if (RegOpenKeyExW(HKEY_LOCAL_MACHINE, L"SOFTWARE\\Archikon", 0, KEY_READ | KEY_WOW64_64KEY, &key) != ERROR_SUCCESS) {
        return L"";
    }
    wchar_t buf[MAX_PATH] = {};
    DWORD size = sizeof(buf);
    DWORD type = 0;
    std::wstring result;
    if (RegQueryValueExW(key, L"InstallDir", nullptr, &type, reinterpret_cast<LPBYTE>(buf), &size) == ERROR_SUCCESS &&
        type == REG_SZ) {
        result = buf;
    }
    RegCloseKey(key);
    return result;
}

std::wstring ConsolePath() {
    // Порядок: рядом с оснасткой (так ставит установщик), затем каталог из
    // реестра, затем Program Files, затем PATH.
    wchar_t module[MAX_PATH] = {};
    HMODULE self = nullptr;
    if (GetModuleHandleExW(GET_MODULE_HANDLE_EX_FLAG_FROM_ADDRESS | GET_MODULE_HANDLE_EX_FLAG_UNCHANGED_REFCOUNT,
                           reinterpret_cast<LPCWSTR>(&ConsolePath), &self)) {
        if (GetModuleFileNameW(self, module, MAX_PATH) > 0) {
            std::wstring dir = module;
            const size_t pos = dir.find_last_of(L"\\/");
            if (pos != std::wstring::npos) {
                std::wstring candidate = dir.substr(0, pos + 1) + L"archikon.exe";
                if (GetFileAttributesW(candidate.c_str()) != INVALID_FILE_ATTRIBUTES) return candidate;
            }
            // Оснастка лежит в console\, консоль — уровнем выше (Program Files\Archikon).
            if (pos != std::wstring::npos) {
                std::wstring parent = dir.substr(0, pos);
                const size_t up = parent.find_last_of(L"\\/");
                if (up != std::wstring::npos) {
                    std::wstring candidate = parent.substr(0, up + 1) + L"archikon.exe";
                    if (GetFileAttributesW(candidate.c_str()) != INVALID_FILE_ATTRIBUTES) return candidate;
                }
            }
        }
    }
    // Реестр и Program Files: оснастку могли положить отдельно от консоли.
    const std::wstring install_dir = FromRegistry();
    if (!install_dir.empty()) {
        const std::wstring candidate = install_dir + L"\\archikon.exe";
        if (GetFileAttributesW(candidate.c_str()) != INVALID_FILE_ATTRIBUTES) return candidate;
    }

    wchar_t program_files[MAX_PATH] = {};
    if (GetEnvironmentVariableW(L"ProgramFiles", program_files, MAX_PATH) > 0) {
        const std::wstring candidate = std::wstring(program_files) + L"\\Archikon\\archikon.exe";
        if (GetFileAttributesW(candidate.c_str()) != INVALID_FILE_ATTRIBUTES) return candidate;
    }

    return L"archikon.exe";
}

Api::Api() : console_(ConsolePath()) {}

Result Api::Run(const std::vector<std::wstring>& args) const {
    Result res;
    res.ok = false;
    if (console_.empty()) {
        res.error = L"не найден archikon.exe: переустановите Архикон";
        return res;
    }

    std::wstring cmdline = Quote(console_);
    for (const auto& a : args) {
        cmdline += L" ";
        cmdline += Quote(a);
    }

    SECURITY_ATTRIBUTES sa{};
    sa.nLength = sizeof(sa);
    sa.bInheritHandle = TRUE;

    HANDLE out_read = nullptr, out_write = nullptr;
    HANDLE err_read = nullptr, err_write = nullptr;
    if (!CreatePipe(&out_read, &out_write, &sa, 0) || !CreatePipe(&err_read, &err_write, &sa, 0)) {
        res.error = L"не создать канал вывода";
        return res;
    }
    SetHandleInformation(out_read, HANDLE_FLAG_INHERIT, 0);
    SetHandleInformation(err_read, HANDLE_FLAG_INHERIT, 0);

    STARTUPINFOW si{};
    si.cb = sizeof(si);
    si.dwFlags = STARTF_USESTDHANDLES;
    si.hStdOutput = out_write;
    si.hStdError = err_write;
    si.hStdInput = nullptr;

    PROCESS_INFORMATION pi{};
    std::vector<wchar_t> mutable_cmd(cmdline.begin(), cmdline.end());
    mutable_cmd.push_back(L'\0');

    const BOOL started = CreateProcessW(nullptr, mutable_cmd.data(), nullptr, nullptr, TRUE,
                                        CREATE_NO_WINDOW, nullptr, nullptr, &si, &pi);
    CloseHandle(out_write);
    CloseHandle(err_write);
    if (!started) {
        CloseHandle(out_read);
        CloseHandle(err_read);
        res.error = L"не запустить archikon.exe";
        return res;
    }

    res.out = WideToUtf8(ReadAll(out_read));
    res.err = WideToUtf8(ReadAll(err_read));
    WaitForSingleObject(pi.hProcess, 60000);
    DWORD code = 1;
    GetExitCodeProcess(pi.hProcess, &code);
    CloseHandle(pi.hThread);
    CloseHandle(pi.hProcess);
    CloseHandle(out_read);
    CloseHandle(err_read);

    res.exit_code = static_cast<int>(code);
    res.ok = (code == 0);
    if (!res.ok) {
        std::wstring text = Utf8ToWide(res.err);
        if (text.empty()) text = Utf8ToWide(res.out);
        res.error = text.empty() ? L"консоль завершилась с ошибкой" : text;
    }
    return res;
}

JsonValue Api::Call(const std::vector<std::wstring>& args, std::wstring* error) {
    std::vector<std::wstring> full = args;
    full.push_back(L"--json");
    Result res = Run(full);
    if (!res.ok) {
        if (error) *error = res.error;
        return JsonValue();
    }
    std::string parse_error;
    JsonValue value = JsonValue::Parse(res.out, &parse_error);
    if (!parse_error.empty()) {
        if (error) *error = L"не разобрать ответ консоли: " + Utf8ToWide(parse_error);
        return JsonValue();
    }
    return value;
}

// ── Загрузка данных ────────────────────────────────────────────────────────

namespace {

std::wstring ModeWord(const std::wstring& mode) {
    if (mode == L"NORMAL") return L"работает";
    if (mode == L"LOCKED") return L"заблокирован (нужна фраза)";
    if (mode == L"RECOVERY") return L"чистый инстанс (нужно восстановление)";
    return mode;
}

std::wstring StatusWord(const std::wstring& status) {
    if (status == L"OK") return L"готова";
    if (status == L"DEGRADED") return L"с оговорками";
    if (status == L"PARKED") return L"отложена";
    if (status == L"SUSPECT") return L"под сомнением";
    if (status == L"MISSING") return L"пропала";
    if (status == L"IGNORED") return L"исключена";
    if (status == L"DISCOVERED") return L"найдена";
    return status;
}

} // namespace

bool LoadSummary(Api& api, Summary& out, std::wstring* error) {
    JsonValue st = api.Call({L"status"}, error);
    if (!st.IsObject()) return false;
    out.version = st.Get("state").Get("version").Str();
    out.mode = ModeWord(st.Get("state").Get("mode").Str());
    out.listen = st.Get("remote_access").Get("listen").Str();
    out.access = st.Get("remote_access").Get("enabled").Bool() ? L"из сети" : L"только с этой машины";
    out.total_count = static_cast<int>(st.Get("sources").Size());
    int protected_count = 0;
    for (const auto& s : st.Get("sources").Items()) {
        const std::wstring status = s.Get("status").Str();
        if (status == L"OK" || status == L"DEGRADED") ++protected_count;
    }
    out.protected_count = protected_count;
    out.alerts = static_cast<int>(st.Get("alerts").Size());
    std::wstring storage;
    for (const auto& d : st.Get("destinations").Items()) {
        if (!storage.empty()) storage += L"; ";
        storage += d.Get("name").Str();
        const JsonValue& space = d.Get("space");
        if (space.IsObject()) {
            storage += L" (свободно " + space.Get("free_bytes").NumText() + L" Б)";
        }
    }
    out.storage = storage;
    return true;
}

bool LoadBases(Api& api, std::vector<BaseRow>& out, std::wstring* error) {
    JsonValue list = api.Call({L"sources", L"--all"}, error);
    if (!list.IsArray()) return false;
    out.clear();
    for (const auto& s : list.Items()) {
        BaseRow row;
        row.name = s.Get("name").Str();
        row.status = StatusWord(s.Get("status").Str());
        const JsonValue& cfg = s.Get("configuration");
        if (cfg.IsObject() && !cfg.Get("name").IsNull()) {
            row.config = cfg.Get("name").Str();
            if (!cfg.Get("version").IsNull()) row.config += L" " + cfg.Get("version").Str();
        }
        row.coordinate = s.Get("coordinate").Str();
        out.push_back(row);
    }
    return true;
}

bool LoadPoints(Api& api, const std::wstring& source, std::vector<PointRow>& out, std::wstring* error) {
    std::vector<std::wstring> args = {L"points"};
    if (!source.empty()) {
        args.push_back(L"--source");
        args.push_back(source);
    }
    JsonValue list = api.Call(args, error);
    if (!list.IsArray()) return false;
    out.clear();
    for (const auto& p : list.Items()) {
        PointRow row;
        row.base_name = p.Get("source_name").Str();
        row.when = p.Get("created_at").Str();
        row.verified = p.Get("restorable").Bool() ? L"проверена" : L"не проверена";
        row.snapshot = p.Get("snapshot_mode").Str();
        out.push_back(row);
    }
    return true;
}

bool LoadAlerts(Api& api, std::vector<AlertRow>& out, std::wstring* error) {
    JsonValue list = api.Call({L"alerts", L"-n", L"200"}, error);
    if (!list.IsArray()) return false;
    out.clear();
    for (const auto& a : list.Items()) {
        AlertRow row;
        row.severity = a.Get("severity").Str();
        row.base_name = a.Get("source_name").Str();
        // title — то же словарное описание, что печатает консоль; код события
        // оставляем запасным вариантом (старый archikon.exe его не отдаёт).
        row.what = a.Get("title").Str();
        if (row.what.empty()) row.what = a.Get("type").Str();
        row.when = a.Get("created_at").Str();
        out.push_back(row);
    }
    return true;
}

bool LoadTasks(Api& api, std::vector<TaskRow>& out, std::wstring* error) {
    JsonValue list = api.Call({L"tasks", L"-n", L"50"}, error);
    if (!list.IsArray()) return false;
    out.clear();
    for (const auto& t : list.Items()) {
        TaskRow row;
        row.base_name = t.Get("source_name").Str();
        row.result = t.Get("status").Str();
        row.when = t.Get("started_at").Str();
        row.detail = t.Get("error").Str();
        out.push_back(row);
    }
    return true;
}

bool BackupNow(Api& api, const std::wstring& base_name, std::wstring* error) {
    Result res = api.Run({L"backup", base_name});
    if (!res.ok) {
        if (error) *error = res.error;
        return false;
    }
    return true;
}

bool AckAllAlerts(Api& api, std::wstring* error) {
    Result res = api.Run({L"alerts", L"--ack-all"});
    if (!res.ok) {
        if (error) *error = res.error;
        return false;
    }
    return true;
}

} // namespace ark
