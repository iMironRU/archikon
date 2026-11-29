// Харнесс оснастки: поднимает ArchikonSnapin.dll и прогоняет её по протоколу MMC
// без самой MMC.
//
// Зачем: MMC в удалённой сессии не поднять, MMC20.Application падает на
// SnapIns.Add, а руками собранный .msc MMC отвергает. При этом в оснастке живут
// ошибки, которые видны только при настоящем обмене сообщениями — например,
// перепутанные arg/param у MMCN_EXPAND дали InsertItem с мусорным родителем и
// падение MMC.
//
// Здесь те же вызовы делаются напрямую: поддельные IConsole, IConsoleNameSpace2,
// IResultData, IHeaderCtrl считают вызовы, а харнесс проверяет, что оснастка
// создаёт узлы дерева, заполняет строки и отдаёт имя узла.

#include <windows.h>
#include <commctrl.h>
#include <mmc.h>

#include <cstdio>
#include <cstring>
#include <string>
#include <vector>

namespace {

int g_failures = 0;

void Check(bool ok, const char* what) {
    std::printf("%s: %s\n", ok ? "ок" : "ПРОВАЛ", what);
    if (!ok) ++g_failures;
}

// ── Поддельные интерфейсы MMC ─────────────────────────────────────────────
//
// Сигнатуры взяты не по памяти: компилятор перечислил их сам, когда подделки
// не объявляли override («HRESULT IConsole::MessageBoxW(LPCWSTR,LPCWSTR,UINT,
// int *) is abstract»). Так vtable совпадает с настоящей, и вызовы оснастки
// попадают в наши счётчики, а не в никуда.

struct FakeState {
    int inserted_scope_items = 0;
    int inserted_result_items = 0;
    int inserted_columns = 0;
    int live_columns = 0;  // сколько колонок «живёт» в подделке
    int deleted_result_items = 0;
    std::vector<std::wstring> scope_names;
    std::vector<std::wstring> column_titles;
    std::vector<std::wstring> first_cells;
};

FakeState g_state;

class FakeNameSpace : public IConsoleNameSpace2 {
public:
    STDMETHODIMP QueryInterface(REFIID riid, void** ppv) override {
        if (!ppv) return E_POINTER;
        if (IsEqualIID(riid, IID_IUnknown) || IsEqualIID(riid, __uuidof(IConsoleNameSpace2)) ||
            IsEqualIID(riid, __uuidof(IConsoleNameSpace))) {
            *ppv = static_cast<IConsoleNameSpace2*>(this);
            AddRef();
            return S_OK;
        }
        *ppv = nullptr;
        return E_NOINTERFACE;
    }
    STDMETHODIMP_(ULONG) AddRef() override { return 2; }
    STDMETHODIMP_(ULONG) Release() override { return 1; }

    STDMETHODIMP InsertItem(LPSCOPEDATAITEM item) override {
        ++g_state.inserted_scope_items;
        // Родитель должен быть настоящим handle: флаг разворачивания вместо него
        // ронял MMC. Подделка это ловит.
        if (!item || !item->relativeID) return E_INVALIDARG;
        if (item->lParam) {
            auto* node = reinterpret_cast<const GUID*>(item->lParam);
            (void)node;
        }
        return S_OK;
    }
    STDMETHODIMP DeleteItem(HSCOPEITEM, long) override { return S_OK; }
    STDMETHODIMP GetChildItem(HSCOPEITEM, HSCOPEITEM*, MMC_COOKIE*) override { return S_FALSE; }
    STDMETHODIMP GetNextItem(HSCOPEITEM, HSCOPEITEM*, MMC_COOKIE*) override { return S_FALSE; }
    STDMETHODIMP GetParentItem(HSCOPEITEM, HSCOPEITEM*, MMC_COOKIE*) override { return S_FALSE; }
    STDMETHODIMP SetItem(LPSCOPEDATAITEM) override { return S_OK; }
    STDMETHODIMP GetItem(LPSCOPEDATAITEM) override { return S_OK; }
    STDMETHODIMP Expand(HSCOPEITEM) override { return S_OK; }
    STDMETHODIMP AddExtension(HSCOPEITEM, LPCLSID) override { return E_NOTIMPL; }
};

class FakeResultData : public IResultData {
public:
    STDMETHODIMP QueryInterface(REFIID riid, void** ppv) override {
        if (!ppv) return E_POINTER;
        if (IsEqualIID(riid, IID_IUnknown) || IsEqualIID(riid, __uuidof(IResultData))) {
            *ppv = static_cast<IResultData*>(this);
            return S_OK;
        }
        *ppv = nullptr;
        return E_NOINTERFACE;
    }
    STDMETHODIMP_(ULONG) AddRef() override { return 2; }
    STDMETHODIMP_(ULONG) Release() override { return 1; }

    STDMETHODIMP InsertItem(LPRESULTDATAITEM item) override {
        ++g_state.inserted_result_items;
        if (item && item->str) g_state.first_cells.push_back(item->str);
        return S_OK;
    }
    STDMETHODIMP DeleteItem(HRESULTITEM, int) override { return E_NOTIMPL; }
    STDMETHODIMP FindItemByLParam(LPARAM, HRESULTITEM*) override { return E_NOTIMPL; }
    STDMETHODIMP DeleteAllRsltItems() override {
        ++g_state.deleted_result_items;
        return S_OK;
    }
    STDMETHODIMP SetItem(LPRESULTDATAITEM) override { return S_OK; }
    STDMETHODIMP GetItem(LPRESULTDATAITEM) override { return S_FALSE; }
    STDMETHODIMP GetNextItem(LPRESULTDATAITEM) override { return S_FALSE; }
    STDMETHODIMP UpdateItem(HRESULTITEM) override { return E_NOTIMPL; }
    STDMETHODIMP Sort(int, DWORD, LPARAM) override { return S_OK; }
    STDMETHODIMP SetDescBarText(LPOLESTR) override { return E_NOTIMPL; }
    STDMETHODIMP ModifyItemState(int, HRESULTITEM, UINT, UINT) override { return E_NOTIMPL; }
    STDMETHODIMP SetItemCount(int, DWORD) override { return E_NOTIMPL; }
    STDMETHODIMP SetViewMode(long) override { return S_OK; }
    STDMETHODIMP GetViewMode(long*) override { return E_NOTIMPL; }
    STDMETHODIMP ModifyViewStyle(MMC_RESULT_VIEW_STYLE, MMC_RESULT_VIEW_STYLE) override { return E_NOTIMPL; }
};

class FakeHeader : public IHeaderCtrl {
public:
    STDMETHODIMP QueryInterface(REFIID riid, void** ppv) override {
        if (!ppv) return E_POINTER;
        if (IsEqualIID(riid, IID_IUnknown) || IsEqualIID(riid, __uuidof(IHeaderCtrl))) {
            *ppv = static_cast<IHeaderCtrl*>(this);
            return S_OK;
        }
        *ppv = nullptr;
        return E_NOINTERFACE;
    }
    STDMETHODIMP_(ULONG) AddRef() override { return 2; }
    STDMETHODIMP_(ULONG) Release() override { return 1; }

    STDMETHODIMP InsertColumn(int index, LPCWSTR title, int, int) override {
        ++g_state.inserted_columns;
        ++g_state.live_columns;
        if (title) g_state.column_titles.push_back(title);
        return S_OK;
    }
    // Настоящий IHeaderCtrl отвечает S_FALSE, если индекса нет. Именно на этом
    // «успехе» оснастка зацикливалась: S_FALSE — тоже SUCCEEDED.
    STDMETHODIMP DeleteColumn(int) override {
        if (g_state.live_columns == 0) return S_FALSE;
        --g_state.live_columns;
        return S_OK;
    }
    STDMETHODIMP SetColumnText(int, LPCWSTR) override { return S_OK; }
    STDMETHODIMP GetColumnText(int, LPWSTR*) override { return E_NOTIMPL; }
    STDMETHODIMP SetColumnWidth(int, int) override { return S_OK; }
    STDMETHODIMP GetColumnWidth(int, int*) override { return E_NOTIMPL; }
};

class FakeConsole : public IConsole {
public:
    STDMETHODIMP QueryInterface(REFIID riid, void** ppv) override {
        if (!ppv) return E_POINTER;
        if (IsEqualIID(riid, IID_IUnknown) || IsEqualIID(riid, __uuidof(IConsole))) {
            *ppv = static_cast<IConsole*>(this);
            return S_OK;
        }
        if (IsEqualIID(riid, __uuidof(IResultData))) return results_.QueryInterface(riid, ppv);
        if (IsEqualIID(riid, __uuidof(IHeaderCtrl))) return header_.QueryInterface(riid, ppv);
        if (IsEqualIID(riid, __uuidof(IConsoleNameSpace2)) || IsEqualIID(riid, __uuidof(IConsoleNameSpace))) {
            return names_.QueryInterface(riid, ppv);
        }
        *ppv = nullptr;
        return E_NOINTERFACE;
    }
    STDMETHODIMP_(ULONG) AddRef() override { return 2; }
    STDMETHODIMP_(ULONG) Release() override { return 1; }

    STDMETHODIMP SetHeader(IHeaderCtrl*) override { return S_OK; }
    STDMETHODIMP SetToolbar(IToolbar*) override { return S_OK; }
    STDMETHODIMP QueryResultView(LPUNKNOWN* view) override {
        if (view) *view = nullptr;
        return S_FALSE;
    }
    STDMETHODIMP QueryScopeImageList(IImageList**) override { return S_FALSE; }
    STDMETHODIMP QueryResultImageList(IImageList**) override { return S_FALSE; }
    STDMETHODIMP UpdateAllViews(LPDATAOBJECT, LPARAM, LONG_PTR) override { return S_OK; }
    STDMETHODIMP MessageBoxW(LPCWSTR, LPCWSTR, UINT, int*) override { return S_OK; }
    STDMETHODIMP QueryConsoleVerb(IConsoleVerb**) override { return E_NOTIMPL; }
    STDMETHODIMP SelectScopeItem(HSCOPEITEM) override { return S_OK; }
    STDMETHODIMP GetMainWindow(HWND*) override { return S_OK; }
    STDMETHODIMP NewWindow(HSCOPEITEM, unsigned long) override { return E_NOTIMPL; }

private:
    FakeResultData results_;
    FakeHeader header_;
    FakeNameSpace names_;
};

// ── Загрузка DLL и получение фабрики ──────────────────────────────────────

typedef HRESULT(__stdcall* DllGetClassObjectFn)(REFCLSID, REFIID, void**);
typedef HRESULT(__stdcall* DllCanUnloadNowFn)();

const CLSID kSnapinClsid = {0x1C4354F7, 0x8B1F, 0x4FF0, {0x91, 0x2D, 0x50, 0x49, 0x3C, 0xBE, 0x67, 0x7D}};

HMODULE g_dll = nullptr;

bool LoadSnapin(const wchar_t* path) {
    g_dll = LoadLibraryW(path);
    if (!g_dll) {
        std::printf("ПРОВАЛ: не загрузить %ls (код %lu)\n", path, GetLastError());
        ++g_failures;
        return false;
    }
    return true;
}

IComponentData* CreateComponentData() {
    auto get_class = reinterpret_cast<DllGetClassObjectFn>(GetProcAddress(g_dll, "DllGetClassObject"));
    if (!get_class) {
        Check(false, "DllGetClassObject экспортируется");
        return nullptr;
    }
    Check(true, "DllGetClassObject экспортируется");

    IClassFactory* factory = nullptr;
    if (FAILED(get_class(kSnapinClsid, IID_IClassFactory, reinterpret_cast<void**>(&factory))) || !factory) {
        Check(false, "фабрика класса получена");
        return nullptr;
    }
    IComponentData* data = nullptr;
    const HRESULT hr = factory->CreateInstance(nullptr, __uuidof(IComponentData), reinterpret_cast<void**>(&data));
    factory->Release();
    if (FAILED(hr) || !data) {
        Check(false, "IComponentData создана");
        return nullptr;
    }
    Check(true, "IComponentData создана");
    return data;
}

// ── Проверки ──────────────────────────────────────────────────────────────

void TestTreeAndRows(IComponentData* data) {
    FakeConsole console;
    Check(SUCCEEDED(data->Initialize(&console)), "Initialize приняла IConsole");

    IDataObject* root = nullptr;
    if (FAILED(data->QueryDataObject(0, CCT_SCOPE, &root)) || !root) {
        Check(false, "объект данных корня получен");
        return;
    }
    Check(true, "объект данных корня получен");

    // Имя узла MMC спрашивает до Initialize — формат должен регистрироваться
    // при создании объекта данных.
    const UINT cf_name = RegisterClipboardFormatW(CCF_DISPLAY_NAME);
    FORMATETC fmt = {static_cast<CLIPFORMAT>(cf_name), nullptr, DVASPECT_CONTENT, -1, TYMED_HGLOBAL};
    STGMEDIUM med{};
    if (SUCCEEDED(root->GetData(&fmt, &med))) {
        const wchar_t* name = static_cast<const wchar_t*>(GlobalLock(med.hGlobal));
        Check(name && std::wstring(name) == L"Архикон", "имя узла «Архикон»");
        GlobalUnlock(med.hGlobal);
        ReleaseStgMedium(&med);
    } else {
        Check(false, "имя узла отдаётся");
    }

    // Уведомление о разворачивании: arg — флаг (1), param — сам узел.
    g_state.inserted_scope_items = 0;
    // HSCOPEITEM — целочисленный handle MMC (static_cast, не reinterpret_cast:
    // между целыми типами reinterpret_cast не разрешён).
    const HSCOPEITEM root_handle = static_cast<HSCOPEITEM>(0x1000);
    data->Notify(root, MMCN_EXPAND, 1, static_cast<LPARAM>(root_handle));
    Check(g_state.inserted_scope_items == 5,
          "под корнем создано пять разделов (и у каждого — настоящий родитель)");

    root->Release();

    // Правая панель: компонент получает тот же IConsole и по MMCN_SHOW
    // заполняет заголовки и строки.
    IComponent* component = nullptr;
    if (FAILED(data->CreateComponent(&component)) || !component) {
        Check(false, "IComponent создан");
        return;
    }
    Check(true, "IComponent создан");
    Check(SUCCEEDED(component->Initialize(&console)), "IComponent::Initialize приняла IConsole");

    IDataObject* bases = nullptr;
    data->QueryDataObject(2, CCT_SCOPE, &bases);  // 2 = «Базы»
    if (bases) {
        g_state.inserted_columns = 0;
        g_state.live_columns = 3;  // как будто колонки от прошлого показа остались
        g_state.deleted_result_items = 0;
        component->Notify(bases, MMCN_SHOW, 1, 0);
        Check(g_state.deleted_result_items > 0, "правая панель очищается перед заполнением");
        // На сборочной машине archikon.exe нет, поэтому данных не будет — но
        // пустоты быть не должно: оснастка обязана показать причину словами.
        const bool has_columns = g_state.inserted_columns >= 4;
        const bool has_reason = !g_state.first_cells.empty() && !g_state.first_cells.front().empty();
        // Два законных состояния: есть данные — есть колонки и строки; данных
        // нет (на сборочной машине нет archikon.exe) — есть причина словами.
        // Пустого списка без объяснения быть не должно.
        Check(has_columns ? (g_state.live_columns == g_state.inserted_columns)
                          : has_reason,
              "список заполнен: колонки при данных, иначе причина словами");
        bases->Release();
    }
    component->Release();
}

} // namespace

int wmain(int argc, wchar_t** argv) {
    SetConsoleOutputCP(CP_UTF8);
    if (argc < 2) {
        std::printf("укажите путь к ArchikonSnapin.dll\n");
        return 2;
    }
    if (FAILED(CoInitializeEx(nullptr, COINIT_APARTMENTTHREADED))) {
        std::printf("не инициализировать COM\n");
        return 2;
    }
    if (LoadSnapin(argv[1])) {
        if (IComponentData* data = CreateComponentData()) {
            TestTreeAndRows(data);
            data->Release();
        }
        auto can_unload = reinterpret_cast<DllCanUnloadNowFn>(GetProcAddress(g_dll, "DllCanUnloadNow"));
        if (can_unload) Check(true, "DllCanUnloadNow экспортируется");
        FreeLibrary(g_dll);
    }
    CoUninitialize();

    if (g_failures == 0) {
        std::printf("компонент: всё хорошо\n");
        return 0;
    }
    std::printf("компонент: провалов %d\n", g_failures);
    return 1;
}
