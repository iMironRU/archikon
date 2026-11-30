// Харнесс оснастки: поднимает ArchikonSnapin.dll и проверяет то, что MMC
// действительно спрашивает у оснастки — без самой MMC.
//
// Почему так: MMC в удалённой сессии не поднять, MMC20.Application падает на
// SnapIns.Add, а руками собранный .msc MMC отвергает. При этом именно в обмене
// данными живут ошибки вроде «данные только через GetDataHere» — на них MMC
// отвечает «не удаётся инициализировать оснастку», и найти это иначе дорого.
//
// Проверки:
//   1. DLL экспортирует DllGetClassObject/DllCanUnloadNow;
//   2. IComponentData создаётся по CLSID;
//   3. объект данных отдаёт имя и тип узла ЧЕРЕЗ GetDataHere (как просит MMC);
//   4. GetDisplayInfo отдаёт имена разделов по cookie;
//   5. IComponent создаётся, и его Initialize честно отказывает, если консоль не
//      даёт IConsole2 (контракт из рабочей оснастки Эмулкона).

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

// ── Загрузка DLL ──────────────────────────────────────────────────────────

typedef HRESULT(__stdcall* DllGetClassObjectFn)(REFCLSID, REFIID, void**);

const CLSID kSnapinClsid = {0x1C4354F7, 0x8B1F, 0x4FF0, {0x91, 0x2D, 0x50, 0x49, 0x3C, 0xBE, 0x67, 0x7D}};

HMODULE g_dll = nullptr;

// ── Заглушка консоли ──────────────────────────────────────────────────────
//
// Оснастка берёт из консоли IConsole2/IConsoleNameSpace. Заглушка их не даёт —
// Initialize обязан вернуть E_NOINTERFACE, а не притвориться готовым.

class FakeConsole : public IConsole {
public:
    STDMETHODIMP QueryInterface(REFIID, void** ppv) override {
        if (!ppv) return E_POINTER;
        *ppv = nullptr;
        return E_NOINTERFACE;
    }
    STDMETHODIMP_(ULONG) AddRef() override { return 2; }
    STDMETHODIMP_(ULONG) Release() override { return 1; }

    STDMETHODIMP SetHeader(IHeaderCtrl*) override { return E_NOTIMPL; }
    STDMETHODIMP SetToolbar(IToolbar*) override { return E_NOTIMPL; }
    STDMETHODIMP QueryResultView(LPUNKNOWN*) override { return E_NOTIMPL; }
    STDMETHODIMP QueryScopeImageList(IImageList**) override { return E_NOTIMPL; }
    STDMETHODIMP QueryResultImageList(IImageList**) override { return E_NOTIMPL; }
    STDMETHODIMP UpdateAllViews(LPDATAOBJECT, LPARAM, LONG_PTR) override { return S_OK; }
    STDMETHODIMP MessageBoxW(LPCWSTR, LPCWSTR, UINT, int*) override { return S_OK; }
    STDMETHODIMP QueryConsoleVerb(IConsoleVerb**) override { return E_NOTIMPL; }
    STDMETHODIMP SelectScopeItem(HSCOPEITEM) override { return S_OK; }
    STDMETHODIMP GetMainWindow(HWND*) override { return S_OK; }
    STDMETHODIMP NewWindow(HSCOPEITEM, unsigned long) override { return E_NOTIMPL; }
};

// ── Приёмник меню ─────────────────────────────────────────────────────────
//
// MMC отдаёт оснастке колбэк, в который та добавляет пункты. Считаем их.

class FakeMenu : public IContextMenuCallback {
public:
    STDMETHODIMP QueryInterface(REFIID, void** ppv) override {
        if (!ppv) return E_POINTER;
        *ppv = nullptr;
        return E_NOINTERFACE;
    }
    STDMETHODIMP_(ULONG) AddRef() override { return 2; }
    STDMETHODIMP_(ULONG) Release() override { return 1; }

    STDMETHODIMP AddItem(LPCONTEXTMENUITEM item) override {
        if (item && item->strName) names.push_back(item->strName);
        return S_OK;
    }

    std::vector<std::wstring> names;
};

// ── Чтение объекта данных ─────────────────────────────────────────────────

// readName — то же, что делает MMC: выделяет HGLOBAL и просит GetDataHere.
std::wstring readName(IDataObject* obj) {
    HGLOBAL h = GlobalAlloc(GMEM_SHARE | GMEM_MOVEABLE | GMEM_ZEROINIT, 4096);
    if (!h) return L"";
    FORMATETC f{static_cast<CLIPFORMAT>(RegisterClipboardFormatW(CCF_DISPLAY_NAME)), nullptr, DVASPECT_CONTENT, -1,
                TYMED_HGLOBAL};
    STGMEDIUM m{};
    m.tymed = TYMED_HGLOBAL;
    m.hGlobal = h;
    std::wstring name;
    if (SUCCEEDED(obj->GetDataHere(&f, &m))) {
        if (const auto* text = static_cast<const wchar_t*>(GlobalLock(h))) {
            name = text;
            GlobalUnlock(h);
        }
    }
    GlobalFree(h);
    return name;
}

bool readNodeType(IDataObject* obj, GUID* out) {
    HGLOBAL h = GlobalAlloc(GMEM_SHARE | GMEM_MOVEABLE | GMEM_ZEROINIT, sizeof(GUID));
    if (!h) return false;
    FORMATETC f{static_cast<CLIPFORMAT>(RegisterClipboardFormatW(CCF_NODETYPE)), nullptr, DVASPECT_CONTENT, -1,
                TYMED_HGLOBAL};
    STGMEDIUM m{};
    m.tymed = TYMED_HGLOBAL;
    m.hGlobal = h;
    bool ok = false;
    if (SUCCEEDED(obj->GetDataHere(&f, &m))) {
        if (const auto* p = static_cast<const GUID*>(GlobalLock(h))) {
            *out = *p;
            ok = true;
            GlobalUnlock(h);
        }
    }
    GlobalFree(h);
    return ok;
}

// ── Проверки ──────────────────────────────────────────────────────────────

bool loadSnapin(const wchar_t* path) {
    g_dll = LoadLibraryW(path);
    if (!g_dll) {
        std::printf("ПРОВАЛ: не загрузить %ls (код %lu)\n", path, GetLastError());
        ++g_failures;
        return false;
    }
    Check(GetProcAddress(g_dll, "DllGetClassObject") != nullptr, "DllGetClassObject экспортируется");
    Check(GetProcAddress(g_dll, "DllCanUnloadNow") != nullptr, "DllCanUnloadNow экспортируется");
    return true;
}

IComponentData* createComponentData() {
    auto get_class = reinterpret_cast<DllGetClassObjectFn>(GetProcAddress(g_dll, "DllGetClassObject"));
    if (!get_class) return nullptr;
    IClassFactory* factory = nullptr;
    if (FAILED(get_class(kSnapinClsid, IID_IClassFactory, reinterpret_cast<void**>(&factory))) || !factory) {
        Check(false, "фабрика класса получена");
        return nullptr;
    }
    IComponentData* data = nullptr;
    const HRESULT hr = factory->CreateInstance(nullptr, __uuidof(IComponentData), reinterpret_cast<void**>(&data));
    factory->Release();
    Check(SUCCEEDED(hr) && data != nullptr, "IComponentData создана");
    return data;
}

void testDataObjects(IComponentData* data) {
    IDataObject* root = nullptr;
    if (FAILED(data->QueryDataObject(0, CCT_SCOPE, &root)) || !root) {
        Check(false, "объект данных корня получен");
        return;
    }
    Check(readName(root) == L"Архикон", "имя корня — «Архикон» (через GetDataHere, как просит MMC)");
    GUID type{};
    Check(readNodeType(root, &type), "тип корня читается");
    root->Release();

    // Раздел «Базы» — cookie 2.
    IDataObject* bases = nullptr;
    if (SUCCEEDED(data->QueryDataObject(2, CCT_SCOPE, &bases)) && bases) {
        Check(readName(bases) == L"Базы", "имя раздела «Базы»");
        bases->Release();
    } else {
        Check(false, "объект данных раздела получен");
    }
}

void testDisplayInfo(IComponentData* data) {
    // MMC спрашивает имена по lParam = cookie узла.
    const struct {
        LPARAM cookie;
        const wchar_t* name;
    } expected[] = {{0, L"Архикон"}, {1, L"Сводка"}, {2, L"Базы"}, {3, L"Точки"}, {4, L"Алерты"}, {5, L"Задачи"}};
    bool all_ok = true;
    for (const auto& e : expected) {
        SCOPEDATAITEM item{};
        item.mask = SDI_STR;
        item.lParam = e.cookie;
        if (FAILED(data->GetDisplayInfo(&item)) || !item.displayname ||
            std::wstring(item.displayname) != e.name) {
            all_ok = false;
        }
    }
    Check(all_ok, "GetDisplayInfo отдаёт имена всех шести узлов");
}

void testMenus(IComponentData* data) {
    IExtendContextMenu* menu = nullptr;
    if (FAILED(data->QueryInterface(__uuidof(IExtendContextMenu), reinterpret_cast<void**>(&menu))) || !menu) {
        Check(false, "IExtendContextMenu есть");
        return;
    }
    Check(true, "IExtendContextMenu есть");

    bool has_refresh = false, has_panel = false;
    if (IDataObject* root = nullptr; SUCCEEDED(data->QueryDataObject(0, CCT_SCOPE, &root)) && root) {
        FakeMenu sink;
        long allowed = CCM_INSERTIONALLOWED_TOP;
        menu->AddMenuItems(root, &sink, &allowed);
        for (const auto& name : sink.names) {
            if (name == L"Обновить") has_refresh = true;
            if (name.rfind(L"Открыть панель", 0) == 0) has_panel = true;
        }
        root->Release();
    }
    Check(has_refresh && has_panel, "меню корня: «Обновить» и «Открыть панель в браузере»");

    bool has_ack = false;
    if (IDataObject* alerts = nullptr; SUCCEEDED(data->QueryDataObject(4, CCT_SCOPE, &alerts)) && alerts) {
        FakeMenu sink;
        long allowed = CCM_INSERTIONALLOWED_TOP;
        menu->AddMenuItems(alerts, &sink, &allowed);
        for (const auto& name : sink.names) {
            if (name.rfind(L"Подтвердить все", 0) == 0) has_ack = true;
        }
        alerts->Release();
    }
    Check(has_ack, "меню «Алерты»: «Подтвердить все алерты…»");
    bool has_csv = false;
    for (const auto& name : sink.names) {
        if (name.rfind(L"Экспортировать в CSV", 0) == 0) has_csv = true;
    }
    Check(has_csv, "меню раздела: «Экспортировать в CSV…»");

    menu->Release();
}

void testPropertyPages(IComponentData* data) {
    IExtendPropertySheet2* sheets = nullptr;
    if (FAILED(data->QueryInterface(__uuidof(IExtendPropertySheet2), reinterpret_cast<void**>(&sheets))) || !sheets) {
        Check(false, "IExtendPropertySheet2 есть");
        return;
    }
    Check(true, "IExtendPropertySheet2 есть");

    bool scope_ok = false, result_no = true;
    if (IDataObject* root = nullptr; SUCCEEDED(data->QueryDataObject(0, CCT_SCOPE, &root)) && root) {
        scope_ok = sheets->QueryPagesFor(root) == S_OK;
        root->Release();
    }
    Check(scope_ok, "«Свойства» предлагаются для раздела дерева");
    sheets->Release();
    (void)result_no;
}

void testComponent(IComponentData* data) {
    IComponent* component = nullptr;
    if (FAILED(data->CreateComponent(&component)) || !component) {
        Check(false, "IComponent создан");
        return;
    }
    Check(true, "IComponent создан");

    // Контракт: без IConsole2 оснастка не притворяется готовой.
    FakeConsole console;
    const HRESULT hr = component->Initialize(&console);
    Check(hr == E_NOINTERFACE, "Initialize честно отказывает без IConsole2");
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
    if (loadSnapin(argv[1])) {
        if (IComponentData* data = createComponentData()) {
            testDataObjects(data);
            testDisplayInfo(data);
            testMenus(data);
            testPropertyPages(data);
            testComponent(data);
            data->Release();
        }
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
