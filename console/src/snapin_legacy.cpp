// Оснастка MMC «Архикон» — оболочка над консолью archikon (#39).
//
// Ничего не решает сама: дерево, списки и действия берут данные из archikon.exe
// (см. api.h). Так панель, консоль и оснастка показывают одно и то же.
//
// COM без ATL: MMC требует IComponentData/IComponent, остальное — по вкусу.
// Грабли, на которые уже наступали в Эмулконе и которые учтены здесь:
//   • форматы буфера обмена (CCF_DISPLAY_NAME, CCF_NODETYPE) регистрируются при
//     создании объекта данных — MMC спрашивает имя узла ДО Initialize;
//   • MMC освобождает объект данных, а список детей у него уже скопирован —
//     поэтому данные узла держим в структуре, а не в объекте;
//   • .msc-файл установщик пишет готовым XML: MMC20.Application на Windows 11
//     падает на любой оснастке.

#include <windows.h>
#include <commctrl.h>

// mmc.h объявляет интерфейсы через MIDL_INTERFACE, но символов __uuidof(IComponentData)
// и компании в uuid.lib нет. initguid.h заставляет объявления стать определениями
// — иначе линковка падает на шести unresolved external.
#include <initguid.h>
#include <mmc.h>
#include <objbase.h>
#include <shlwapi.h>

#include <cstdio>
#include <cstring>
#include <string>
#include <vector>

#include "api.h"

#pragma comment(lib, "ole32.lib")
#pragma comment(lib, "uuid.lib")
#pragma comment(lib, "shlwapi.lib")
#pragma comment(lib, "comctl32.lib")

namespace {

// ── Идентификаторы ─────────────────────────────────────────────────────────

// {1C4354F7-8B1F-4FF0-912D-50493CBE677D} — оснастка Архикона.
const CLSID CLSID_ArchikonSnapin =
    {0x1C4354F7, 0x8B1F, 0x4FF0, {0x91, 0x2D, 0x50, 0x49, 0x3C, 0xBE, 0x67, 0x7D}};

// {DEADBEEF-0001-...} — типы узлов.
const GUID GUID_Root    = {0xDEADBEEF, 0x0001, 0x4A11, {0x9B, 0x11, 0x00, 0x11, 0x22, 0x33, 0x44, 0x01}};
const GUID GUID_Summary = {0xDEADBEEF, 0x0002, 0x4A11, {0x9B, 0x11, 0x00, 0x11, 0x22, 0x33, 0x44, 0x02}};
const GUID GUID_Bases   = {0xDEADBEEF, 0x0003, 0x4A11, {0x9B, 0x11, 0x00, 0x11, 0x22, 0x33, 0x44, 0x03}};
const GUID GUID_Points  = {0xDEADBEEF, 0x0004, 0x4A11, {0x9B, 0x11, 0x00, 0x11, 0x22, 0x33, 0x44, 0x04}};
const GUID GUID_Alerts  = {0xDEADBEEF, 0x0005, 0x4A11, {0x9B, 0x11, 0x00, 0x11, 0x22, 0x33, 0x44, 0x05}};
const GUID GUID_Tasks   = {0xDEADBEEF, 0x0006, 0x4A11, {0x9B, 0x11, 0x00, 0x11, 0x22, 0x33, 0x44, 0x06}};

// Форматы буфера: MMC требует их регистрации до первого запроса.
UINT g_cfDisplayName = 0;
UINT g_cfNodeType = 0;
UINT g_cfSnapinClsid = 0;

// Статические GUID типов узлов (CCF_NODETYPE отдаётся как GUID).
struct NodeType {
    const GUID* guid;
    const wchar_t* label;
};
const NodeType g_nodeTypes[] = {
    {&GUID_Root, L"Архикон"},
    {&GUID_Summary, L"Сводка"},
    {&GUID_Bases, L"Базы"},
    {&GUID_Points, L"Точки"},
    {&GUID_Alerts, L"Алерты"},
    {&GUID_Tasks, L"Задачи"},
};

const wchar_t* LabelOf(const GUID& guid) {
    for (const auto& nt : g_nodeTypes) {
        if (IsEqualGUID(*nt.guid, guid)) return nt.label;
    }
    return L"";
}

// Наше содержимое узла: только тип. Данные для списков грузятся при активации.
struct NodeData {
    GUID type;
};

// Item — строка списка. cookie кодирует «узел + индекс», чтобы GetDisplayInfo
// мог достать строку без хранения объектов на каждую запись.
struct ItemRow {
    std::vector<std::wstring> columns;
};

struct NodeSnapshot {
    std::vector<std::vector<std::wstring>> rows;  // [строка][колонка]
    std::vector<std::wstring> headers;
    std::wstring error;
};

LONG g_serverLocks = 0;

// LogLoad — след загрузки оснастки. MMC при сбое оснастки не говорит ничего
// внятного, поэтому пишем строку в %ProgramData%\Archikon\console.log:
// есть строка — оснастку MMC действительно поднял.
void LogLoad(const wchar_t* what);
void LogQuery(const char* who, REFIID riid, HRESULT hr);
void LogStep(const wchar_t* what, HRESULT hr) {
    wchar_t buf[256];
    swprintf_s(buf, L"%s -> 0x%08X", what, static_cast<unsigned>(hr));
    LogLoad(buf);
}

void LogLoad(const wchar_t* what) {
    wchar_t dir[MAX_PATH] = {};
    if (GetEnvironmentVariableW(L"ProgramData", dir, MAX_PATH) == 0) return;
    const std::wstring path = std::wstring(dir) + L"\\Archikon\\console.log";
    CreateDirectoryW((std::wstring(dir) + L"\\Archikon").c_str(), nullptr);

    SYSTEMTIME st{};
    GetLocalTime(&st);
    wchar_t line[512];
    swprintf_s(line, L"%04d-%02d-%02d %02d:%02d:%02d %s\r\n", st.wYear, st.wMonth, st.wDay, st.wHour, st.wMinute,
               st.wSecond, what);

    HANDLE file = CreateFileW(path.c_str(), FILE_APPEND_DATA, FILE_SHARE_READ, nullptr, OPEN_ALWAYS,
                              FILE_ATTRIBUTE_NORMAL, nullptr);
    if (file == INVALID_HANDLE_VALUE) return;
    DWORD written = 0;
    int len = WideCharToMultiByte(CP_UTF8, 0, line, -1, nullptr, 0, nullptr, nullptr);
    if (len > 1) {
        std::string utf8(static_cast<size_t>(len - 1), '\0');
        WideCharToMultiByte(CP_UTF8, 0, line, -1, &utf8[0], len, nullptr, nullptr);
        WriteFile(file, utf8.data(), static_cast<DWORD>(utf8.size()), &written, nullptr);
    }
    CloseHandle(file);
}

// Какой интерфейс спросили и что ответили — единственный способ понять, почему
// MMC говорит «не удаётся инициализировать оснастку».
void LogQuery(const char* who, REFIID riid, HRESULT hr) {
    wchar_t iid_text[64] = {};
    StringFromGUID2(riid, iid_text, 64);
    wchar_t line[256];
    swprintf_s(line, L"QI %S %s -> 0x%08X", who, iid_text, static_cast<unsigned>(hr));
    LogLoad(line);
}

// Данные узлов дерева: адреса стабильны, MMC держит их как lParam.
NodeData g_staticNodes[8];

void InitStaticNodes() {
    for (size_t i = 0; i < sizeof(g_nodeTypes) / sizeof(g_nodeTypes[0]); ++i) {
        g_staticNodes[i].type = *g_nodeTypes[i].guid;
    }
}

void RegisterClipboardFormats() {
    static bool done = false;
    if (done) return;
    g_cfDisplayName = RegisterClipboardFormatW(CCF_DISPLAY_NAME);
    g_cfNodeType = RegisterClipboardFormatW(CCF_NODETYPE);
    g_cfSnapinClsid = RegisterClipboardFormatW(CCF_SNAPIN_CLASSID);
    done = true;
}

// ── IDataObject (объект узла) ──────────────────────────────────────────────

class CDataObject : public IDataObject {
public:
    explicit CDataObject(const NodeData& node) : node_(node) { ++g_serverLocks; RegisterClipboardFormats(); }
    ~CDataObject() { --g_serverLocks; }

    // IUnknown
    STDMETHODIMP QueryInterface(REFIID riid, void** ppv) override {
        if (!ppv) return E_POINTER;
        const bool ok = IsEqualIID(riid, IID_IUnknown) || IsEqualIID(riid, IID_IDataObject);
        LogQuery("DataObject", riid, ok ? S_OK : E_NOINTERFACE);
        if (!ok) {
            *ppv = nullptr;
            return E_NOINTERFACE;
        }
        *ppv = static_cast<IDataObject*>(this);
        AddRef();
        return S_OK;
    }
    STDMETHODIMP_(ULONG) AddRef() override { return InterlockedIncrement(&refs_); }
    STDMETHODIMP_(ULONG) Release() override {
        const ULONG n = InterlockedDecrement(&refs_);
        if (n == 0) delete this;
        return n;
    }

    // IDataObject
    STDMETHODIMP GetData(LPFORMATETC format, LPSTGMEDIUM medium) override {
        if (!format || !medium) return E_POINTER;
        {
            static int calls = 0;
            if (calls++ < 10) {
                wchar_t line[128];
                swprintf_s(line, L"DataObject::GetData cf=%u", static_cast<unsigned>(format->cfFormat));
                LogLoad(line);
            }
        }
        if (format->cfFormat == g_cfDisplayName) {
            std::wstring name = LabelOf(node_.type);
            return SaveString(name, medium);
        }
        if (format->cfFormat == g_cfNodeType) {
            medium->tymed = TYMED_HGLOBAL;
            medium->hGlobal = GlobalAlloc(GMEM_SHARE | GMEM_MOVEABLE, sizeof(GUID));
            if (!medium->hGlobal) return E_OUTOFMEMORY;
            if (auto* p = static_cast<GUID*>(GlobalLock(medium->hGlobal))) {
                *p = node_.type;
                GlobalUnlock(medium->hGlobal);
            }
            medium->pUnkForRelease = nullptr;
            return S_OK;
        }
        if (format->cfFormat == g_cfSnapinClsid) {
            medium->tymed = TYMED_HGLOBAL;
            medium->hGlobal = GlobalAlloc(GMEM_SHARE | GMEM_MOVEABLE, sizeof(CLSID));
            if (!medium->hGlobal) return E_OUTOFMEMORY;
            if (auto* p = static_cast<CLSID*>(GlobalLock(medium->hGlobal))) {
                *p = CLSID_ArchikonSnapin;
                GlobalUnlock(medium->hGlobal);
            }
            medium->pUnkForRelease = nullptr;
            return S_OK;
        }
        return DV_E_FORMATETC;
    }
    STDMETHODIMP GetDataHere(LPFORMATETC, LPSTGMEDIUM) override { return E_NOTIMPL; }
    STDMETHODIMP QueryGetData(LPFORMATETC format) override {
        if (!format) return E_POINTER;
        return (format->cfFormat == g_cfDisplayName || format->cfFormat == g_cfNodeType ||
                format->cfFormat == g_cfSnapinClsid)
                   ? S_OK
                   : DV_E_FORMATETC;
    }
    STDMETHODIMP GetCanonicalFormatEtc(LPFORMATETC, LPFORMATETC out) override {
        if (out) out->ptd = nullptr;
        return E_NOTIMPL;
    }
    STDMETHODIMP SetData(LPFORMATETC, LPSTGMEDIUM, BOOL) override { return E_NOTIMPL; }
    STDMETHODIMP EnumFormatEtc(DWORD direction, LPENUMFORMATETC* out) override {
        if (!out) return E_POINTER;
        static FORMATETC formats[3] = {};
        static ENUM_FORMATETC_ITEM items[3];
        (void)items;
        if (direction != DATADIR_GET) return E_NOTIMPL;
        formats[0] = {static_cast<CLIPFORMAT>(g_cfDisplayName), nullptr, DVASPECT_CONTENT, -1, TYMED_HGLOBAL};
        formats[1] = {static_cast<CLIPFORMAT>(g_cfNodeType), nullptr, DVASPECT_CONTENT, -1, TYMED_HGLOBAL};
        formats[2] = {static_cast<CLIPFORMAT>(g_cfSnapinClsid), nullptr, DVASPECT_CONTENT, -1, TYMED_HGLOBAL};
        return CreateFormatEnumerator(formats, 3, out);
    }
    STDMETHODIMP DAdvise(FORMATETC*, DWORD, LPADVISESINK, DWORD*) override { return OLE_E_ADVISENOTSUPPORTED; }
    STDMETHODIMP DUnadvise(DWORD) override { return OLE_E_ADVISENOTSUPPORTED; }
    STDMETHODIMP EnumDAdvise(LPENUMSTATDATA*) override { return OLE_E_ADVISENOTSUPPORTED; }

private:
    // Минимальный перечислитель форматов: MMC только читает.
    struct ENUM_FORMATETC_ITEM {};

    static HRESULT SaveString(const std::wstring& text, STGMEDIUM* medium) {
        const size_t bytes = (text.size() + 1) * sizeof(wchar_t);
        medium->tymed = TYMED_HGLOBAL;
        medium->hGlobal = GlobalAlloc(GMEM_SHARE | GMEM_MOVEABLE, bytes);
        if (!medium->hGlobal) return E_OUTOFMEMORY;
        if (auto* p = static_cast<wchar_t*>(GlobalLock(medium->hGlobal))) {
            memcpy(p, text.c_str(), bytes);
            GlobalUnlock(medium->hGlobal);
        }
        medium->pUnkForRelease = nullptr;
        return S_OK;
    }

    static HRESULT CreateFormatEnumerator(FORMATETC* formats, UINT count, LPENUMFORMATETC* out);

    NodeData node_;
    LONG refs_ = 1;
};

class CFormatEnum : public IEnumFORMATETC {
public:
    CFormatEnum(FORMATETC* formats, UINT count) : formats_(formats, formats + count) {}
    STDMETHODIMP QueryInterface(REFIID riid, void** ppv) override {
        if (!ppv) return E_POINTER;
        if (IsEqualIID(riid, IID_IUnknown) || IsEqualIID(riid, IID_IEnumFORMATETC)) {
            *ppv = static_cast<IEnumFORMATETC*>(this);
            AddRef();
            return S_OK;
        }
        *ppv = nullptr;
        return E_NOINTERFACE;
    }
    STDMETHODIMP_(ULONG) AddRef() override { return InterlockedIncrement(&refs_); }
    STDMETHODIMP_(ULONG) Release() override {
        const ULONG n = InterlockedDecrement(&refs_);
        if (n == 0) delete this;
        return n;
    }
    STDMETHODIMP Next(ULONG count, LPFORMATETC out, ULONG* fetched) override {
        ULONG done = 0;
        while (done < count && pos_ < formats_.size()) {
            out[done++] = formats_[pos_++];
        }
        if (fetched) *fetched = done;
        return done == count ? S_OK : S_FALSE;
    }
    STDMETHODIMP Skip(ULONG count) override {
        pos_ += count;
        return pos_ < formats_.size() ? S_OK : S_FALSE;
    }
    STDMETHODIMP Reset() override {
        pos_ = 0;
        return S_OK;
    }
    STDMETHODIMP Clone(LPENUMFORMATETC* out) override {
        auto* copy = new CFormatEnum(formats_.data(), static_cast<UINT>(formats_.size()));
        copy->pos_ = pos_;
        return copy->QueryInterface(IID_IEnumFORMATETC, reinterpret_cast<void**>(out));
    }

private:
    std::vector<FORMATETC> formats_;
    size_t pos_ = 0;
    LONG refs_ = 1;
};

HRESULT CDataObject::CreateFormatEnumerator(FORMATETC* formats, UINT count, LPENUMFORMATETC* out) {
    auto* item = new CFormatEnum(formats, count);
    return item->QueryInterface(IID_IEnumFORMATETC, reinterpret_cast<void**>(out));
}

} // namespace

namespace {

// ── Состояние оснастки ─────────────────────────────────────────────────────
//
// Данные узла грузятся один раз на активацию и лежат здесь же: списки в MMC
// перерисовываются часто, а запускать консоль на каждую отрисовку — дорого.

struct ScopeState {
    GUID type = GUID_Root;
    std::vector<std::wstring> headers;
    std::vector<std::vector<std::wstring>> rows;
    std::wstring error;
};

ark::Api& Api() {
    static ark::Api api;
    return api;
}

std::wstring NowStamp() {
    SYSTEMTIME st{};
    GetLocalTime(&st);
    wchar_t buf[32];
    swprintf_s(buf, L"%02d.%02d.%04d %02d:%02d", st.wDay, st.wMonth, st.wYear, st.wHour, st.wMinute);
    return buf;
}

bool IsKnownType(const GUID& g) {
    for (const auto& nt : g_nodeTypes) {
        if (IsEqualGUID(*nt.guid, g)) return true;
    }
    return false;
}

// LoadScope заполняет состояние узла данными из консоли.
void LoadScope(ScopeState& state) {
    state.headers.clear();
    state.rows.clear();
    state.error.clear();

    if (IsEqualGUID(state.type, GUID_Summary)) {
        ark::Summary s;
        std::wstring error;
        if (!ark::LoadSummary(Api(), s, &error)) {
            state.error = error;
            return;
        }
        state.headers = {L"Показатель", L"Значение"};
        state.rows = {
            {L"Версия", s.version},
            {L"Режим", s.mode},
            {L"Панель", s.listen},
            {L"Доступ к панели", s.access},
            {L"Баз под защитой", std::to_wstring(s.protected_count) + L" из " + std::to_wstring(s.total_count)},
            {L"Алертов", std::to_wstring(s.alerts)},
            {L"Хранилища", s.storage},
            {L"Обновлено", NowStamp()},
        };
        return;
    }
    if (IsEqualGUID(state.type, GUID_Bases)) {
        std::vector<ark::BaseRow> bases;
        std::wstring error;
        if (!ark::LoadBases(Api(), bases, &error)) {
            state.error = error;
            return;
        }
        state.headers = {L"База", L"Состояние", L"Конфигурация", L"Где"};
        for (const auto& b : bases) {
            state.rows.push_back({b.name, b.status, b.config, b.coordinate});
        }
        return;
    }
    if (IsEqualGUID(state.type, GUID_Points)) {
        std::vector<ark::PointRow> points;
        std::wstring error;
        if (!ark::LoadPoints(Api(), L"", points, &error)) {
            state.error = error;
            return;
        }
        state.headers = {L"База", L"Когда", L"Проверка", L"Снимок"};
        for (const auto& p : points) {
            state.rows.push_back({p.base_name, p.when, p.verified, p.snapshot});
        }
        return;
    }
    if (IsEqualGUID(state.type, GUID_Alerts)) {
        std::vector<ark::AlertRow> alerts;
        std::wstring error;
        if (!ark::LoadAlerts(Api(), alerts, &error)) {
            state.error = error;
            return;
        }
        state.headers = {L"Важность", L"База", L"Что случилось", L"Когда"};
        for (const auto& a : alerts) {
            state.rows.push_back({a.severity, a.base_name, a.what, a.when});
        }
        return;
    }
    if (IsEqualGUID(state.type, GUID_Tasks)) {
        std::vector<ark::TaskRow> tasks;
        std::wstring error;
        if (!ark::LoadTasks(Api(), tasks, &error)) {
            state.error = error;
            return;
        }
        state.headers = {L"База", L"Итог", L"Когда", L"Подробности"};
        for (const auto& t : tasks) {
            state.rows.push_back({t.base_name, t.result, t.when, t.detail});
        }
        return;
    }
}

class CComponent;

// ── CComponentData ─────────────────────────────────────────────────────────

class CComponentData : public IComponentData, public IPersistStream {
public:
    CComponentData() { ++g_serverLocks; RegisterClipboardFormats(); }
    ~CComponentData() { --g_serverLocks; }

    // IUnknown
    STDMETHODIMP QueryInterface(REFIID riid, void** ppv) override {
        if (!ppv) return E_POINTER;
        HRESULT hr = S_OK;
        if (IsEqualIID(riid, IID_IUnknown) || IsEqualIID(riid, __uuidof(IComponentData))) {
            *ppv = static_cast<IComponentData*>(this);
        } else if (false) {
            // IPersistStream у IComponentData не отдаём: рабочая оснастка Эмулкона
            // его не реализует вовсе, а с ним MMC уходит в ветку «сохранённое
            // состояние» и не строит дерево.
        } else {
            *ppv = nullptr;
            hr = E_NOINTERFACE;
        }
        LogQuery("ComponentData", riid, hr);
        if (FAILED(hr)) return hr;
        AddRef();
        return S_OK;
    }
    STDMETHODIMP_(ULONG) AddRef() override { return InterlockedIncrement(&refs_); }
    STDMETHODIMP_(ULONG) Release() override {
        const ULONG n = InterlockedDecrement(&refs_);
        if (n == 0) delete this;
        return n;
    }

    // IComponentData
    STDMETHODIMP GetDisplayInfo(SCOPEDATAITEM* item) override {
        if (!item) return E_POINTER;
        {
            static int calls = 0;
            if (calls++ < 8) {
                wchar_t line[160];
                swprintf_s(line, L"ComponentData::GetDisplayInfo lParam=%lld mask=0x%X",
                           static_cast<long long>(item->lParam), item->mask);
                LogLoad(line);
            }
        }
        // lParam = 0 — это КОРЕНЬ консоли: MMC вставил его сам по .msc, наш
        // параметр туда не попал. Раньше здесь возвращался E_POINTER, и MMC
        // отвечал «не удаётся инициализировать оснастку».
        const NodeData* node = item->lParam ? reinterpret_cast<const NodeData*>(item->lParam) : &g_staticNodes[0];
        if (item->mask & SDI_STR) {
            item->displayname = const_cast<LPOLESTR>(LabelOf(node->type));
        }
        if (item->mask & SDI_IMAGE) item->nImage = 0;
        if (item->mask & SDI_OPENIMAGE) item->nOpenImage = 0;
        return S_OK;
    }
    STDMETHODIMP CompareObjects(IDataObject* a, IDataObject* b) override {
        GUID ta{}, tb{};
        if (!ReadNode(a, &ta) || !ReadNode(b, &tb)) return E_POINTER;
        return IsEqualGUID(ta, tb) ? S_OK : S_FALSE;
    }
    STDMETHODIMP CreateComponent(LPCOMPONENT* out) override;
    // Внимание к параметрам: у MMCN_EXPAND arg — это флаг «разворачивают ли»
    // (BOOL), а сам узел приходит в param (HSCOPEITEM). Перепутанные местами,
    // они давали InsertItem с мусорным родителем, и MMC падал с
    // RPC_E_SERVERFAULT при добавлении оснастки.
    STDMETHODIMP Notify(LPDATAOBJECT, MMC_NOTIFY_TYPE event, LPARAM arg, LPARAM param) override {
        {
            wchar_t line[128];
            swprintf_s(line, L"ComponentData::Notify событие %d arg=%lld param=%lld", static_cast<int>(event),
                       static_cast<long long>(arg), static_cast<long long>(param));
            LogLoad(line);
        }
        if (event == MMCN_EXPAND && arg != 0 && console_) {
            InsertChildren(param);
        }
        return S_OK;
    }
    STDMETHODIMP QueryDataObject(MMC_COOKIE cookie, DATA_OBJECT_TYPES type, LPDATAOBJECT* out) override {
        if (!out) return E_POINTER;
        {
            wchar_t line[128];
            swprintf_s(line, L"ComponentData::QueryDataObject cookie=%lld type=%d", static_cast<long long>(cookie),
                       static_cast<int>(type));
            LogLoad(line);
        }
        NodeData node;
        if (cookie == 0) {
            node.type = GUID_Root;
        } else if (cookie >= 1 && cookie <= static_cast<MMC_COOKIE>(sizeof(g_nodeTypes) / sizeof(g_nodeTypes[0]) - 1)) {
            node.type = *g_nodeTypes[cookie].guid;
        } else {
            return E_INVALIDARG;
        }
        (void)type;
        auto* object = new CDataObject(node);
        return object->QueryInterface(IID_IDataObject, reinterpret_cast<void**>(out));
    }
    STDMETHODIMP Initialize(LPUNKNOWN unknown) override {
        if (!unknown) return E_INVALIDARG;
        InitStaticNodes();
        LogLoad(L"оснастка загружена (IComponentData::Initialize)");
        // MMC даёт сюда IUnknown консоли. Если QI не удался — MMC скажет
        // «не удаётся инициализировать оснастку», поэтому результат пишем в журнал.
        const HRESULT hr = unknown->QueryInterface(__uuidof(IConsole), reinterpret_cast<void**>(&console_));
        LogStep(L"IComponentData::Initialize: QI IConsole", hr);
        return hr;
    }
    STDMETHODIMP Destroy() override { return S_OK; }

    // IPersistStream: состояние не сохраняем — консоль каждый раз читает свежее.
    STDMETHODIMP GetClassID(CLSID* clsid) override {
        if (!clsid) return E_POINTER;
        *clsid = CLSID_ArchikonSnapin;
        return S_OK;
    }
    STDMETHODIMP IsDirty() override { return S_FALSE; }
    STDMETHODIMP Load(IStream*) override { return S_OK; }
    STDMETHODIMP Save(IStream*, BOOL) override { return S_OK; }
    STDMETHODIMP GetSizeMax(ULARGE_INTEGER* size) override {
        if (size) size->QuadPart = 0;
        return S_OK;
    }

private:
    // ReadNode копирует тип узла из объекта данных. Возвращать указатель внутрь
    // STGMEDIUM нельзя: ReleaseStgMedium освобождает память, и чтение после неё
    // даёт мусор (в оснастке это выглядело как «узел не опознан» и пустой список).
    static bool ReadNode(IDataObject* object, GUID* type) {
        if (!object || !type) return false;
        FORMATETC format = {static_cast<CLIPFORMAT>(g_cfNodeType), nullptr, DVASPECT_CONTENT, -1, TYMED_HGLOBAL};
        STGMEDIUM medium{};
        if (FAILED(object->GetData(&format, &medium))) return false;
        bool ok = false;
        if (auto* raw = static_cast<GUID*>(GlobalLock(medium.hGlobal))) {
            *type = *raw;
            ok = true;
            GlobalUnlock(medium.hGlobal);
        }
        ReleaseStgMedium(&medium);
        return ok;
    }

    // InsertChildren наполняет дерево: под корнем — пять разделов.
    //
    // Память под SDI_PARAM живёт всё время работы оснастки: MMC не освобождает
    // lParam, а спрашивает его при каждой отрисовке. Поэтому массив статический,
    // а не new на каждый разворот.
    void InsertChildren(LPARAM parent_handle) {
        IConsoleNameSpace2* names = nullptr;
        const HRESULT hr_names = console_->QueryInterface(__uuidof(IConsoleNameSpace2), reinterpret_cast<void**>(&names));
        LogStep(L"InsertChildren: QI IConsoleNameSpace2", hr_names);
        if (FAILED(hr_names) || !names) return;

        for (size_t i = 1; i < sizeof(g_nodeTypes) / sizeof(g_nodeTypes[0]); ++i) {
            SCOPEDATAITEM item{};
            // Набор полей — как в рабочей оснастке Эмулкона: имена через
            // MMC_CALLBACK (их отдаёт GetDisplayInfo), SDI_PARENT обязателен.
            item.mask = SDI_STR | SDI_PARAM | SDI_IMAGE | SDI_OPENIMAGE | SDI_PARENT | SDI_CHILDREN;
            item.relativeID = static_cast<HSCOPEITEM>(parent_handle);
            item.displayname = MMC_CALLBACK;
            item.nImage = 0;
            item.nOpenImage = 0;
            item.cChildren = 0;  // у разделов нет своих детей
            item.lParam = reinterpret_cast<LPARAM>(&g_staticNodes[i]);
            const HRESULT hr = names->InsertItem(&item);
            LogStep(L"InsertChildren: InsertItem", hr);
        }
        names->Release();
    }

    IConsole* console_ = nullptr;
    LONG refs_ = 1;
};

// ── CComponent ─────────────────────────────────────────────────────────────

class CComponent : public IComponent {
public:
    CComponent() { ++g_serverLocks; RegisterClipboardFormats(); }
    ~CComponent() {
        if (console_) console_->Release();
        --g_serverLocks;
    }

    STDMETHODIMP QueryInterface(REFIID riid, void** ppv) override {
        if (!ppv) return E_POINTER;
        const bool ok = IsEqualIID(riid, IID_IUnknown) || IsEqualIID(riid, __uuidof(IComponent));
        LogQuery("Component", riid, ok ? S_OK : E_NOINTERFACE);
        if (!ok) {
            *ppv = nullptr;
            return E_NOINTERFACE;
        }
        *ppv = static_cast<IComponent*>(this);
        AddRef();
        return S_OK;
    }
    STDMETHODIMP_(ULONG) AddRef() override { return InterlockedIncrement(&refs_); }
    STDMETHODIMP_(ULONG) Release() override {
        const ULONG n = InterlockedDecrement(&refs_);
        if (n == 0) delete this;
        return n;
    }

    // Внимание: у IComponent::Initialize параметр — LPCONSOLE, а не LPUNKNOWN
    // (у IComponentData — наоборот, IUnknown). Разница стоила двух сборок.
    STDMETHODIMP Initialize(LPCONSOLE console) override {
        if (console_) console_->Release();
        console_ = console;
        if (console_) console_->AddRef();
        LogLoad(console_ ? L"IComponent::Initialize: IConsole есть" : L"IComponent::Initialize: IConsole пуст");
        return S_OK;
    }

    STDMETHODIMP Notify(LPDATAOBJECT data, MMC_NOTIFY_TYPE event, LPARAM, LPARAM) override {
        if (!data) return E_POINTER;
        {
            wchar_t buf[128];
            swprintf_s(buf, L"Notify событие %d", static_cast<int>(event));
            LogLoad(buf);
        }
        switch (event) {
        case MMCN_SELECT:
        case MMCN_SHOW:
        case MMCN_REFRESH: {
            GUID type{};
            if (!ReadNode(data, &type)) return S_FALSE;
            state_.type = type;
            LoadScope(state_);
            FillResult();
            return S_OK;
        }
        default:
            return S_FALSE;
        }
    }

    STDMETHODIMP QueryDataObject(MMC_COOKIE cookie, DATA_OBJECT_TYPES type, LPDATAOBJECT* out) override {
        if (!out) return E_POINTER;
        {
            wchar_t line[128];
            swprintf_s(line, L"Component::QueryDataObject cookie=%lld type=%d", static_cast<long long>(cookie),
                       static_cast<int>(type));
            LogLoad(line);
        }
        // cookie строки: index + 1; узел берём текущий.
        NodeData node;
        node.type = state_.type;
        (void)cookie;
        (void)type;
        auto* object = new CDataObject(node);
        return object->QueryInterface(IID_IDataObject, reinterpret_cast<void**>(out));
    }

    STDMETHODIMP GetResultViewType(MMC_COOKIE cookie, LPOLESTR* view, long* options) override {
        // Список с колонками: для таблиц данных это то, что нужно.
        if (view) *view = nullptr;
        if (options) *options = 0;
        {
            wchar_t line[128];
            swprintf_s(line, L"GetResultViewType cookie=%lld -> список", static_cast<long long>(cookie));
            LogLoad(line);
        }
        return S_FALSE;
    }

    STDMETHODIMP GetDisplayInfo(RESULTDATAITEM* item) override {
        if (!item) return E_POINTER;
        {
            static int calls = 0;
            if (calls++ < 12) {
                wchar_t line[160];
                swprintf_s(line, L"Component::GetDisplayInfo row=%lld col=%d mask=0x%X",
                           static_cast<long long>(item->lParam), static_cast<int>(item->nCol), item->mask);
                LogLoad(line);
            }
        }
        const size_t index = static_cast<size_t>(item->lParam ? item->lParam - 1 : 0);
        if (index >= state_.rows.size()) return S_FALSE;
        const auto& row = state_.rows[index];
        if ((item->mask & RDI_STR) && item->nCol < row.size()) {
            item->str = const_cast<LPOLESTR>(row[item->nCol].c_str());
        }
        if (item->mask & RDI_IMAGE) item->nImage = 0;
        return S_OK;
    }

    STDMETHODIMP CompareObjects(IDataObject* a, IDataObject* b) override {
        return (a == b) ? S_OK : S_FALSE;
    }

    STDMETHODIMP Destroy(MMC_COOKIE) override { return S_OK; }

private:
    // ReadNode копирует тип узла из объекта данных. Возвращать указатель внутрь
    // STGMEDIUM нельзя: ReleaseStgMedium освобождает память, и чтение после неё
    // даёт мусор (в оснастке это выглядело как «узел не опознан» и пустой список).
    static bool ReadNode(IDataObject* object, GUID* type) {
        if (!object || !type) return false;
        FORMATETC format = {static_cast<CLIPFORMAT>(g_cfNodeType), nullptr, DVASPECT_CONTENT, -1, TYMED_HGLOBAL};
        STGMEDIUM medium{};
        if (FAILED(object->GetData(&format, &medium))) return false;
        bool ok = false;
        if (auto* raw = static_cast<GUID*>(GlobalLock(medium.hGlobal))) {
            *type = *raw;
            ok = true;
            GlobalUnlock(medium.hGlobal);
        }
        ReleaseStgMedium(&medium);
        return ok;
    }

    // FillResult перерисовывает правую панель: заголовки колонок и строки.
    void FillResult() {
        if (!console_) return;
        IResultData* result = nullptr;
        if (FAILED(console_->QueryInterface(__uuidof(IResultData), reinterpret_cast<void**>(&result))) || !result) return;

        result->DeleteAllRsltItems();
        IHeaderCtrl* header = nullptr;
        if (SUCCEEDED(console_->QueryInterface(__uuidof(IHeaderCtrl), reinterpret_cast<void**>(&header))) && header) {
            // В IHeaderCtrl нет «удалить все». Удаляем ровно столько, сколько
            // сами добавили: «пока DeleteColumn не вернёт ошибку» — это вечный
            // цикл, потому что S_FALSE тоже успех (S_FALSE = «индекса нет»).
            for (size_t i = 0; i < columns_; ++i) {
                header->DeleteColumn(0);
            }
            columns_ = 0;
            for (size_t i = 0; i < state_.headers.size(); ++i) {
                if (SUCCEEDED(header->InsertColumn(static_cast<int>(i), state_.headers[i].c_str(), LVCFMT_LEFT, 180))) {
                    ++columns_;
                }
            }
            header->Release();
        }

        if (!state_.error.empty()) {
            RESULTDATAITEM item{};
            item.mask = RDI_STR | RDI_PARAM;
            item.nCol = 0;
            item.str = const_cast<LPOLESTR>(state_.error.c_str());
            item.lParam = 1;
            state_.rows.clear();
            state_.rows.push_back({state_.error});
            result->InsertItem(&item);
            result->Release();
            return;
        }

        for (size_t i = 0; i < state_.rows.size(); ++i) {
            RESULTDATAITEM item{};
            item.mask = RDI_STR | RDI_PARAM;
            item.nCol = 0;
            item.str = const_cast<LPOLESTR>(state_.rows[i][0].c_str());
            item.lParam = static_cast<LPARAM>(i + 1);
            result->InsertItem(&item);
        }
        result->Release();
    }

    IConsole* console_ = nullptr;
    ScopeState state_;
    size_t columns_ = 0;  // сколько колонок мы сами добавили
    LONG refs_ = 1;
};

// Реализация объявлена в CComponentData раньше, чем появился CComponent:
// компилятору нужен полный тип, чтобы создать объект.
STDMETHODIMP CComponentData::CreateComponent(LPCOMPONENT* out) {
    if (!out) return E_POINTER;
    auto* component = new CComponent();
    const HRESULT hr = component->QueryInterface(__uuidof(IComponent), reinterpret_cast<void**>(out));
    if (FAILED(hr)) component->Release();
    return hr;
}

} // namespace

namespace {

// ── Фабрика класса и экспорт ───────────────────────────────────────────────

class CClassFactory : public IClassFactory {
public:
    STDMETHODIMP QueryInterface(REFIID riid, void** ppv) override {
        if (!ppv) return E_POINTER;
        if (IsEqualIID(riid, IID_IUnknown) || IsEqualIID(riid, IID_IClassFactory)) {
            *ppv = static_cast<IClassFactory*>(this);
            AddRef();
            return S_OK;
        }
        *ppv = nullptr;
        return E_NOINTERFACE;
    }
    STDMETHODIMP_(ULONG) AddRef() override { return InterlockedIncrement(&refs_); }
    STDMETHODIMP_(ULONG) Release() override {
        const ULONG n = InterlockedDecrement(&refs_);
        if (n == 0) delete this;
        return n;
    }
    STDMETHODIMP CreateInstance(LPUNKNOWN outer, REFIID riid, void** ppv) override {
        if (!ppv) return E_POINTER;
        *ppv = nullptr;
        if (outer) return CLASS_E_NOAGGREGATION;
        auto* data = new CComponentData();
        const HRESULT hr = data->QueryInterface(riid, ppv);
        if (FAILED(hr)) data->Release();
        return hr;
    }
    STDMETHODIMP LockServer(BOOL lock) override {
        lock ? InterlockedIncrement(&g_serverLocks) : InterlockedDecrement(&g_serverLocks);
        return S_OK;
    }

private:
    LONG refs_ = 1;
};

// GuidText — GUID в виде {XXXXXXXX-XXXX-XXXX-XXXX-XXXXXXXXXXXX}: под ним MMC
// ищет типы узлов в реестре.
std::wstring GuidText(const GUID& guid) {
    wchar_t buf[40];
    swprintf_s(buf, L"{%08X-%04X-%04X-%02X%02X-%02X%02X%02X%02X%02X%02X}", guid.Data1, guid.Data2, guid.Data3,
               guid.Data4[0], guid.Data4[1], guid.Data4[2], guid.Data4[3], guid.Data4[4], guid.Data4[5],
               guid.Data4[6], guid.Data4[7]);
    return buf;
}

// SetValue — строка реестра, создавая ключ при необходимости.
bool SetValue(const std::wstring& path, const wchar_t* name, const std::wstring& value) {
    HKEY key = nullptr;
    if (RegCreateKeyExW(HKEY_LOCAL_MACHINE, path.c_str(), 0, nullptr, 0, KEY_WRITE | KEY_WOW64_64KEY, nullptr, &key,
                        nullptr) != ERROR_SUCCESS) {
        return false;
    }
    const DWORD bytes = static_cast<DWORD>((value.size() + 1) * sizeof(wchar_t));
    const LONG rc = RegSetValueExW(key, name, 0, REG_SZ, reinterpret_cast<const BYTE*>(value.c_str()), bytes);
    RegCloseKey(key);
    return rc == ERROR_SUCCESS;
}

// Путь к самой DLL. GetModuleFileNameW(nullptr) здесь не годится: regsvr32
// загружает нашу DLL внутри себя, и nullptr вернёт путь к regsvr32.exe — так в
// InprocServer32 попадал regsvr32, а MMC падал с CO_E_ERRORINDLL.
std::wstring OwnModulePath() {
    HMODULE self = nullptr;
    if (!GetModuleHandleExW(GET_MODULE_HANDLE_EX_FLAG_FROM_ADDRESS | GET_MODULE_HANDLE_EX_FLAG_UNCHANGED_REFCOUNT,
                            reinterpret_cast<LPCWSTR>(&OwnModulePath), &self)) {
        return L"";
    }
    wchar_t module[MAX_PATH] = {};
    if (GetModuleFileNameW(self, module, MAX_PATH) == 0) return L"";
    return module;
}

// Запись ключей регистрации оснастки: без них MMC не найдёт CLSID.
HRESULT RegisterServer(BOOL install) {
    const wchar_t* clsid_text = L"{1C4354F7-8B1F-4FF0-912D-50493CBE677D}";
    const wchar_t* key = L"SOFTWARE\\Microsoft\\MMC\\SnapIns\\{1C4354F7-8B1F-4FF0-912D-50493CBE677D}";

    if (!install) {
        for (size_t i = 0; i < sizeof(g_nodeTypes) / sizeof(g_nodeTypes[0]); ++i) {
            RegDeleteTreeW(HKEY_LOCAL_MACHINE,
                           (L"SOFTWARE\\Microsoft\\MMC\\NodeTypes\\" + GuidText(*g_nodeTypes[i].guid)).c_str());
        }
        SHDeleteKeyW(HKEY_LOCAL_MACHINE, key);
        SHDeleteKeyW(HKEY_LOCAL_MACHINE, L"SOFTWARE\\Classes\\CLSID\\{1C4354F7-8B1F-4FF0-912D-50493CBE677D}");
        return S_OK;
    }

    const std::wstring module_path = OwnModulePath();
    if (module_path.empty()) return E_FAIL;
    const wchar_t* module = module_path.c_str();

    HKEY hkey = nullptr;
    if (RegCreateKeyExW(HKEY_LOCAL_MACHINE, key, 0, nullptr, 0, KEY_WRITE, nullptr, &hkey, nullptr) != ERROR_SUCCESS) {
        return E_FAIL;
    }
    RegSetValueExW(hkey, L"NameString", 0, REG_SZ, reinterpret_cast<const BYTE*>(L"Архикон"),
                   static_cast<DWORD>((wcslen(L"Архикон") + 1) * sizeof(wchar_t)));
    RegSetValueExW(hkey, L"StandAlone", 0, REG_SZ, reinterpret_cast<const BYTE*>(L""), sizeof(wchar_t));
    RegSetValueExW(hkey, L"Version", 0, REG_SZ, reinterpret_cast<const BYTE*>(L"1.0"),
                   static_cast<DWORD>((wcslen(L"1.0") + 1) * sizeof(wchar_t)));
    RegSetValueExW(hkey, L"Provider", 0, REG_SZ, reinterpret_cast<const BYTE*>(L"Архикон"),
                   static_cast<DWORD>((wcslen(L"Архикон") + 1) * sizeof(wchar_t)));
    RegCloseKey(hkey);

    // Типы узлов: без них MMC отвечает «не удаётся инициализировать оснастку»,
    // хотя DLL загружена и Initialize прошла. Каждый GUID из дерева должен быть
    // зарегистрирован и у оснастки, и в общем списке MMC.
    const std::wstring snapin_key = key;
    for (size_t i = 0; i < sizeof(g_nodeTypes) / sizeof(g_nodeTypes[0]); ++i) {
        const std::wstring type_text = GuidText(*g_nodeTypes[i].guid);
        SetValue(snapin_key + L"\\NodeTypes\\" + type_text, nullptr, L"");
        SetValue(L"SOFTWARE\\Microsoft\\MMC\\NodeTypes\\" + type_text, nullptr, g_nodeTypes[i].label);
    }

    // CLSID → InprocServer32 с полным путём к DLL.
    HKEY clsid_key = nullptr;
    if (RegCreateKeyExW(HKEY_LOCAL_MACHINE,
                        L"SOFTWARE\\Classes\\CLSID\\{1C4354F7-8B1F-4FF0-912D-50493CBE677D}\\InprocServer32",
                        0, nullptr, 0, KEY_WRITE, nullptr, &clsid_key, nullptr) != ERROR_SUCCESS) {
        return E_FAIL;
    }
    RegSetValueExW(clsid_key, nullptr, 0, REG_SZ, reinterpret_cast<const BYTE*>(module),
                   static_cast<DWORD>((wcslen(module) + 1) * sizeof(wchar_t)));
    RegSetValueExW(clsid_key, L"ThreadingModel", 0, REG_SZ, reinterpret_cast<const BYTE*>(L"Apartment"),
                   static_cast<DWORD>((wcslen(L"Apartment") + 1) * sizeof(wchar_t)));
    RegCloseKey(clsid_key);

    (void)clsid_text;
    return S_OK;
}

} // namespace

// ── Экспорт DLL ────────────────────────────────────────────────────────────

STDAPI DllGetClassObject(REFCLSID clsid, REFIID riid, void** ppv) {
    if (!ppv) return E_POINTER;
    if (!IsEqualCLSID(clsid, CLSID_ArchikonSnapin)) return CLASS_E_CLASSNOTAVAILABLE;
    auto* factory = new CClassFactory();
    const HRESULT hr = factory->QueryInterface(riid, ppv);
    if (FAILED(hr)) factory->Release();
    return hr;
}

STDAPI DllCanUnloadNow() {
    return g_serverLocks == 0 ? S_OK : S_FALSE;
}

STDAPI DllRegisterServer() {
    return RegisterServer(TRUE);
}

STDAPI DllUnregisterServer() {
    return RegisterServer(FALSE);
}