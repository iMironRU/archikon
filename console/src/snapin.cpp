// Оснастка MMC «Архикон» — оболочка над консолью archikon (#39).
//
// Устройство повторяет рабочую оснастку Эмулкона (она проверена на живых
// машинах), потому что грабли MMC неочевидны и стоили многих сборок:
//   • MMC забирает данные узла через IDataObject::GetDataHere, а GetData не
//     вызывает вовсе — если GetDataHere не реализован, MMC отвечает «не удаётся
//     инициализировать оснастку»;
//   • имя узла при вставке передаётся как MMC_CALLBACK, реальные имена отдаёт
//     GetDisplayInfo по cookie;
//   • в MMCN_EXPAND флаг разворачивания — в arg, HSCOPEITEM — в param;
//   • типы узлов должны быть зарегистрированы в реестре (NodeTypes), иначе MMC
//     не принимает дерево;
//   • .msc пишется по шаблону (deploy/windows/Archikon.msc): файл консоли,
//     собранный не самой MMC, она отвергает.
//
// Логика продукта не дублируется: данные берутся из archikon.exe --json (api.h).

#include <windows.h>
#include <commctrl.h>
#include <mmc.h>
#include <objbase.h>
#include <olectl.h>  // SELFREG_E_CLASS
#include <shlwapi.h>
#include <shellapi.h>  // ShellExecuteW
#include <shlobj.h>    // SHGetStockIconInfo
#include <commdlg.h>  // GetSaveFileNameW (WIN32_LEAN_AND_MEAN его не тянет)

#include <cstdio>
#include <cstring>
#include <mutex>
#include <vector>
#include <string>
#include <vector>

#include "api.h"

#pragma comment(lib, "ole32.lib")
#pragma comment(lib, "uuid.lib")
#pragma comment(lib, "shlwapi.lib")
#pragma comment(lib, "comctl32.lib")
// __uuidof для интерфейсов MMC понимает MSVC; в mingw (сборка для локальной
// проверки) их IID объявлены как обычные символы — отсюда макрос.
#ifdef __MINGW32__
#define ARK_UUIDOF(T) IID_##T
#else
#define ARK_UUIDOF(T) __uuidof(T)
#endif

#pragma comment(lib, "shell32.lib")
#pragma comment(lib, "comdlg32.lib")
#pragma comment(lib, "mmc.lib")  // MMCFreeNotifyHandle/MMCPropertyChangeNotify

namespace {

// ── Идентификаторы ─────────────────────────────────────────────────────────

// {1C4354F7-8B1F-4FF0-912D-50493CBE677D} — оснастка Архикона.
const CLSID CLSID_Snapin = {0x1C4354F7, 0x8B1F, 0x4FF0, {0x91, 0x2D, 0x50, 0x49, 0x3C, 0xBE, 0x67, 0x7D}};
// {2E77C1A4-3B0D-4C55-9E62-71B0D4A8F305} — «О программе» (ISnapinAbout).
const CLSID CLSID_About = {0x2E77C1A4, 0x3B0D, 0x4C55, {0x9E, 0x62, 0x71, 0xB0, 0xD4, 0xA8, 0xF3, 0x05}};

const GUID kNodeRoot = {0xDEADBEEF, 0x0001, 0x4A11, {0x9B, 0x11, 0x00, 0x11, 0x22, 0x33, 0x44, 0x01}};
const GUID kNodeSummary = {0xDEADBEEF, 0x0002, 0x4A11, {0x9B, 0x11, 0x00, 0x11, 0x22, 0x33, 0x44, 0x02}};
const GUID kNodeBases = {0xDEADBEEF, 0x0003, 0x4A11, {0x9B, 0x11, 0x00, 0x11, 0x22, 0x33, 0x44, 0x03}};
const GUID kNodePoints = {0xDEADBEEF, 0x0004, 0x4A11, {0x9B, 0x11, 0x00, 0x11, 0x22, 0x33, 0x44, 0x04}};
const GUID kNodeAlerts = {0xDEADBEEF, 0x0005, 0x4A11, {0x9B, 0x11, 0x00, 0x11, 0x22, 0x33, 0x44, 0x05}};
const GUID kNodeTasks = {0xDEADBEEF, 0x0006, 0x4A11, {0x9B, 0x11, 0x00, 0x11, 0x22, 0x33, 0x44, 0x06}};

const wchar_t* const kSnapinName = L"Архикон";
const wchar_t* const kProvider = L"imiron.ru";
const wchar_t* const kVersion = L"1.0";

// Разделы дерева: cookie = номер, 0 — корень.
const MMC_COOKIE kCookieRoot = 0;
const MMC_COOKIE kCookieSummary = 1;
const MMC_COOKIE kCookieBases = 2;
const MMC_COOKIE kCookiePoints = 3;
const MMC_COOKIE kCookieAlerts = 4;
const MMC_COOKIE kCookieTasks = 5;
const MMC_COOKIE kSectionCount = 5;

// Команды меню «Действие» (они же — панель действий MMC).
enum Command : long {
    kCmdRefresh = 1,
    kCmdOpenPanel,
    kCmdAckAll,
    kCmdBackupNow,
    kCmdExportCsv,
};

HINSTANCE g_module = nullptr;
LONG g_objects = 0;

// ── Журнал ────────────────────────────────────────────────────────────────
//
// MMC при сбое молчит, поэтому след пишется в %ProgramData%\Archikon\console.log.

void logLine(const wchar_t* what) {
    wchar_t dir[MAX_PATH] = {};
    if (GetEnvironmentVariableW(L"ProgramData", dir, MAX_PATH) == 0) return;
    const std::wstring folder = std::wstring(dir) + L"\\Archikon";
    CreateDirectoryW(folder.c_str(), nullptr);
    const std::wstring path = folder + L"\\console.log";

    SYSTEMTIME st{};
    GetLocalTime(&st);
    wchar_t line[512];
    swprintf_s(line, L"%04d-%02d-%02d %02d:%02d:%02d %s\r\n", st.wYear, st.wMonth, st.wDay, st.wHour, st.wMinute,
               st.wSecond, what);

    HANDLE file = CreateFileW(path.c_str(), FILE_APPEND_DATA, FILE_SHARE_READ, nullptr, OPEN_ALWAYS,
                              FILE_ATTRIBUTE_NORMAL, nullptr);
    if (file == INVALID_HANDLE_VALUE) return;
    const int len = WideCharToMultiByte(CP_UTF8, 0, line, -1, nullptr, 0, nullptr, nullptr);
    if (len > 1) {
        std::string utf8(static_cast<size_t>(len - 1), '\0');
        WideCharToMultiByte(CP_UTF8, 0, line, -1, &utf8[0], len, nullptr, nullptr);
        DWORD written = 0;
        WriteFile(file, utf8.data(), static_cast<DWORD>(utf8.size()), &written, nullptr);
    }
    CloseHandle(file);
}

// ── Имена узлов ───────────────────────────────────────────────────────────

const GUID& nodeType(MMC_COOKIE cookie) {
    switch (cookie) {
    case kCookieSummary: return kNodeSummary;
    case kCookieBases: return kNodeBases;
    case kCookiePoints: return kNodePoints;
    case kCookieAlerts: return kNodeAlerts;
    case kCookieTasks: return kNodeTasks;
    default: return kNodeRoot;
    }
}

// mmcCallback — «имя спроси у оснастки»: MMC зовёт GetDisplayInfo. Меняется тип
// макроса между SDK (LPOLESTR в MSVC, OLECHAR* в mingw) — приводим явно.
LPOLESTR mmcCallback() { return reinterpret_cast<LPOLESTR>(MMC_CALLBACK); }

const wchar_t* nodeName(MMC_COOKIE cookie) {
    switch (cookie) {
    case kCookieSummary: return L"Сводка";
    case kCookieBases: return L"Базы";
    case kCookiePoints: return L"Точки";
    case kCookieAlerts: return L"Алерты";
    case kCookieTasks: return L"Задачи";
    default: return kSnapinName;
    }
}

// ── Форматы буфера обмена ─────────────────────────────────────────────────

UINT cfNodeType = 0, cfSzNodeType = 0, cfDisplayName = 0, cfSnapinClsid = 0, cfCookie = 0;

void registerFormats() {
    if (cfCookie) return;
    cfNodeType = RegisterClipboardFormatW(CCF_NODETYPE);
    cfSzNodeType = RegisterClipboardFormatW(CCF_SZNODETYPE);
    cfDisplayName = RegisterClipboardFormatW(CCF_DISPLAY_NAME);
    cfSnapinClsid = RegisterClipboardFormatW(CCF_SNAPIN_CLASSID);
    cfCookie = RegisterClipboardFormatW(L"Archikon.SnapIn.Cookie");
}

struct CookieData {
    MMC_COOKIE cookie;
    DATA_OBJECT_TYPES type;
};


// ── Значки ────────────────────────────────────────────────────────────────
//
// Картинки берём из системы (SHGetStockIconInfo) и своего значка: оснастка не
// тащит за собой графику, а выглядит как родная. MMC просит полосу картинок
// через MMCN_ADD_IMAGES; цвет-маска — чтобы сглаженные края не давали кайму.

const COLORREF kMask = RGB(255, 0, 255);

enum Image { kImgRoot = 0, kImgSummary, kImgBases, kImgPoints, kImgAlerts, kImgTasks, kImgCount };

Image sectionImage(LPARAM cookie) {
    switch (cookie) {
    case 1: return kImgSummary;
    case 2: return kImgBases;
    case 3: return kImgPoints;
    case 4: return kImgAlerts;
    case 5: return kImgTasks;
    default: return kImgRoot;
    }
}

// stockIcon — системный значок Windows нужного размера.
HICON stockIcon(SHSTOCKICONID id, bool large) {
    SHSTOCKICONINFO info{};
    info.cbSize = sizeof(info);
    const UINT flags = large ? SHGSI_ICON | SHGSI_LARGEICON : SHGSI_ICON | SHGSI_SMALLICON;
    if (FAILED(SHGetStockIconInfo(id, flags, &info))) return nullptr;
    return info.hIcon;
}

HICON imageIcon(Image image, int size) {
    switch (image) {
    case kImgRoot: return static_cast<HICON>(LoadImageW(g_module, MAKEINTRESOURCEW(1), IMAGE_ICON, size, size, 0));
    case kImgSummary: return stockIcon(SIID_INFO, size > 16);
    case kImgBases: return stockIcon(SIID_SERVER, size > 16);
    case kImgPoints: return stockIcon(SIID_DOCASSOC, size > 16);
    case kImgAlerts: return stockIcon(SIID_WARNING, size > 16);
    case kImgTasks: return stockIcon(SIID_SOFTWARE, size > 16);
    default: return nullptr;
    }
}

// drawMasked рисует значок с полупрозрачными краями в полосу: альфа
// восстанавливается по двум подложкам (чёрной и белой), иначе вокруг
// сглаженных краёв остаётся кайма цвета маски.
void drawMasked(HDC dc, HICON icon, int x, int size) {
    BITMAPINFO bi{};
    bi.bmiHeader = {sizeof(BITMAPINFOHEADER), size, -size, 1, 32, BI_RGB};
    void* bitsBlack = nullptr;
    void* bitsWhite = nullptr;
    HBITMAP black = CreateDIBSection(dc, &bi, DIB_RGB_COLORS, &bitsBlack, nullptr, 0);
    HBITMAP white = CreateDIBSection(dc, &bi, DIB_RGB_COLORS, &bitsWhite, nullptr, 0);
    if (!black || !white) {
        if (black) DeleteObject(black);
        if (white) DeleteObject(white);
        return;
    }
    HDC mem = CreateCompatibleDC(dc);
    HGDIOBJ old = SelectObject(mem, black);
    RECT r{0, 0, size, size};
    FillRect(mem, &r, static_cast<HBRUSH>(GetStockObject(BLACK_BRUSH)));
    DrawIconEx(mem, 0, 0, icon, size, size, 0, nullptr, DI_NORMAL);
    SelectObject(mem, white);
    FillRect(mem, &r, static_cast<HBRUSH>(GetStockObject(WHITE_BRUSH)));
    DrawIconEx(mem, 0, 0, icon, size, size, 0, nullptr, DI_NORMAL);
    SelectObject(mem, old);
    GdiFlush();
    const auto* pb = static_cast<const BYTE*>(bitsBlack);
    const auto* pw = static_cast<const BYTE*>(bitsWhite);
    for (int y = 0; y < size; ++y) {
        for (int i = 0; i < size; ++i) {
            const BYTE* b = pb + (y * size + i) * 4;
            const BYTE* w = pw + (y * size + i) * 4;
            const int alpha = 255 - (w[1] - b[1]);
            COLORREF c = kMask;
            if (alpha >= 128) {
                const auto un = [alpha](BYTE v) { return static_cast<BYTE>(v * 255 / alpha > 255 ? 255 : v * 255 / alpha); };
                c = RGB(un(b[2]), un(b[1]), un(b[0]));
                if (c == kMask) c = RGB(254, 0, 254);
            }
            SetPixel(dc, x + i, y, c);
        }
    }
    DeleteDC(mem);
    DeleteObject(black);
    DeleteObject(white);
}

// strip — полоса из всех картинок: её ждёт IImageList::ImageListSetStrip.
HBITMAP strip(int size) {
    HDC screen = GetDC(nullptr);
    HDC dc = CreateCompatibleDC(screen);
    HBITMAP bmp = CreateCompatibleBitmap(screen, size * kImgCount, size);
    HGDIOBJ old = SelectObject(dc, bmp);
    for (int i = 0; i < kImgCount; ++i) {
        HICON icon = imageIcon(static_cast<Image>(i), size);
        RECT r{i * size, 0, (i + 1) * size, size};
        HBRUSH brush = CreateSolidBrush(kMask);
        FillRect(dc, &r, brush);
        DeleteObject(brush);
        if (icon) {
            drawMasked(dc, icon, i * size, size);
            DestroyIcon(icon);
        }
    }
    SelectObject(dc, old);
    DeleteDC(dc);
    ReleaseDC(nullptr, screen);
    return bmp;
}

void setImages(IImageList* list) {
    if (!list) return;
    HBITMAP sm = strip(16), lg = strip(32);
    const HRESULT hr =
        list->ImageListSetStrip(reinterpret_cast<LONG_PTR*>(sm), reinterpret_cast<LONG_PTR*>(lg), 0, kMask);
    {
        wchar_t line[128];
        swprintf_s(line, L"значки: ImageListSetStrip -> 0x%08X (мелкая %p, крупная %p)", static_cast<unsigned>(hr),
                   static_cast<void*>(sm), static_cast<void*>(lg));
        logLine(line);
    }
    DeleteObject(sm);
    DeleteObject(lg);
}

// single — одна картинка для «О программе» (значок папки оснастки).
HBITMAP singleImage(Image image, int size) {
    HDC screen = GetDC(nullptr);
    HDC dc = CreateCompatibleDC(screen);
    HBITMAP bmp = CreateCompatibleBitmap(screen, size, size);
    HGDIOBJ old = SelectObject(dc, bmp);
    RECT r{0, 0, size, size};
    HBRUSH brush = CreateSolidBrush(kMask);
    FillRect(dc, &r, brush);
    DeleteObject(brush);
    if (HICON icon = imageIcon(image, size)) {
        drawMasked(dc, icon, 0, size);
        DestroyIcon(icon);
    }
    SelectObject(dc, old);
    DeleteDC(dc);
    ReleaseDC(nullptr, screen);
    return bmp;
}

// ── Объект данных ─────────────────────────────────────────────────────────


class DataObject final : public IDataObject {
public:
    DataObject(MMC_COOKIE cookie, DATA_OBJECT_TYPES type, std::wstring name = {})
        : data_{cookie, type}, name_(std::move(name)) {
        // MMC спрашивает имя и тип узла ещё до Initialize (окно «Добавление оснасток»).
        registerFormats();
        ++g_objects;
    }

    STDMETHODIMP QueryInterface(REFIID riid, void** ppv) override {
        if (!ppv) return E_POINTER;
        if (riid == IID_IUnknown || riid == IID_IDataObject) {
            *ppv = static_cast<IDataObject*>(this);
            AddRef();
            return S_OK;
        }
        *ppv = nullptr;
        return E_NOINTERFACE;
    }
    STDMETHODIMP_(ULONG) AddRef() override { return ++refs_; }
    STDMETHODIMP_(ULONG) Release() override {
        const ULONG n = --refs_;
        if (n == 0) delete this;
        return n;
    }

    // MMC пользуется ТОЛЬКО GetDataHere: буфер выделяет она сама, мы пишем в него.
    STDMETHODIMP GetDataHere(FORMATETC* f, STGMEDIUM* m) override {
        if (!f || !m) return E_POINTER;
        if (m->tymed != TYMED_HGLOBAL || !m->hGlobal) return DV_E_TYMED;
        const GUID& node = nodeType(data_.cookie);
        if (f->cfFormat == cfNodeType) return write(m, &node, sizeof(node));
        if (f->cfFormat == cfSzNodeType) {
            wchar_t text[64] = {};
            const int n = StringFromGUID2(node, text, 64);
            return write(m, text, static_cast<size_t>(n) * sizeof(wchar_t));
        }
        if (f->cfFormat == cfDisplayName) {
            const std::wstring name = !name_.empty() ? name_ : nodeName(data_.cookie);
            return write(m, name.c_str(), (name.size() + 1) * sizeof(wchar_t));
        }
        if (f->cfFormat == cfSnapinClsid) return write(m, &CLSID_Snapin, sizeof(CLSID));
        if (f->cfFormat == cfCookie) return write(m, &data_, sizeof(data_));
        return DV_E_CLIPFORMAT;
    }
    STDMETHODIMP GetData(FORMATETC*, STGMEDIUM*) override { return E_NOTIMPL; }
    STDMETHODIMP QueryGetData(FORMATETC*) override { return E_NOTIMPL; }
    STDMETHODIMP GetCanonicalFormatEtc(FORMATETC*, FORMATETC*) override { return E_NOTIMPL; }
    STDMETHODIMP SetData(FORMATETC*, STGMEDIUM*, BOOL) override { return E_NOTIMPL; }
    STDMETHODIMP EnumFormatEtc(DWORD, IEnumFORMATETC**) override { return E_NOTIMPL; }
    STDMETHODIMP DAdvise(FORMATETC*, DWORD, IAdviseSink*, DWORD*) override { return OLE_E_ADVISENOTSUPPORTED; }
    STDMETHODIMP DUnadvise(DWORD) override { return OLE_E_ADVISENOTSUPPORTED; }
    STDMETHODIMP EnumDAdvise(IEnumSTATDATA**) override { return OLE_E_ADVISENOTSUPPORTED; }

private:
    ~DataObject() { --g_objects; }

    static HRESULT write(STGMEDIUM* m, const void* p, size_t n) {
        IStream* stream = nullptr;
        const HRESULT hr = CreateStreamOnHGlobal(m->hGlobal, FALSE, &stream);
        if (FAILED(hr)) return hr;
        ULONG written = 0;
        stream->Write(p, static_cast<ULONG>(n), &written);
        stream->Release();
        return hr;
    }

    LONG refs_ = 1;
    CookieData data_;
    std::wstring name_;
};

// cookieOf — наш ли объект данных и какой узел за ним.
bool cookieOf(IDataObject* obj, CookieData& out) {
    if (!obj) return false;
    HGLOBAL h = GlobalAlloc(GMEM_SHARE | GMEM_MOVEABLE | GMEM_ZEROINIT, sizeof(CookieData));
    if (!h) return false;
    FORMATETC f{static_cast<CLIPFORMAT>(cfCookie), nullptr, DVASPECT_CONTENT, -1, TYMED_HGLOBAL};
    STGMEDIUM m{};
    m.tymed = TYMED_HGLOBAL;
    m.hGlobal = h;
    bool ok = SUCCEEDED(obj->GetDataHere(&f, &m));
    if (ok) {
        auto* p = static_cast<CookieData*>(GlobalLock(h));
        if (p) out = *p;
        GlobalUnlock(h);
        ok = p != nullptr;
    }
    GlobalFree(h);
    return ok;
}

HRESULT newDataObject(MMC_COOKIE cookie, DATA_OBJECT_TYPES type, IDataObject** pp, const std::wstring& name = {}) {
    if (!pp) return E_POINTER;
    *pp = new (std::nothrow) DataObject(cookie, type, name);
    return *pp ? S_OK : E_OUTOFMEMORY;
}


// ── Страница свойств ──────────────────────────────────────────────────────
//
// Шаблон диалога строим в памяти: .rc с диалогами не нужен, а страница одна —
// «Сведения» с тем же содержимым, что и список раздела.

struct PageContext {
    std::wstring head;
    std::wstring text;
};

std::vector<WORD> dialogTemplate(const wchar_t* title, short cx, short cy) {
    std::vector<WORD> t;
    const auto dword = [&t](DWORD v) {
        t.push_back(LOWORD(v));
        t.push_back(HIWORD(v));
    };
    const auto text = [&t](const wchar_t* s) {
        for (; *s; ++s) t.push_back(*s);
        t.push_back(0);
    };
    dword(WS_CHILD | WS_DISABLED | WS_CAPTION | DS_SETFONT);
    dword(0);        // exStyle
    t.push_back(0);  // элементов нет: всё создаём на WM_INITDIALOG
    t.push_back(0);  // x
    t.push_back(0);  // y
    t.push_back(cx);
    t.push_back(cy);
    t.push_back(0);  // меню
    t.push_back(0);  // класс
    text(title);
    t.push_back(8);  // кегль
    text(L"MS Shell Dlg 2");
    return t;
}

HWND control(HWND dlg, const wchar_t* cls, const wchar_t* text, DWORD style, int x, int y, int w, int h, int id) {
    RECT r{x, y, x + w, y + h};
    MapDialogRect(dlg, &r);
    const DWORD ex = wcscmp(cls, L"EDIT") == 0 ? WS_EX_CLIENTEDGE : 0;
    HWND c = CreateWindowExW(ex, cls, text, WS_CHILD | WS_VISIBLE | style, r.left, r.top, r.right - r.left,
                             r.bottom - r.top, dlg, reinterpret_cast<HMENU>(static_cast<INT_PTR>(id)), g_module,
                             nullptr);
    SendMessageW(c, WM_SETFONT, SendMessageW(dlg, WM_GETFONT, 0, 0), FALSE);
    return c;
}

INT_PTR CALLBACK textPageProc(HWND dlg, UINT msg, WPARAM, LPARAM lp) {
    if (msg != WM_INITDIALOG) return FALSE;
    auto* page = reinterpret_cast<PageContext*>(reinterpret_cast<LPPROPSHEETPAGEW>(lp)->lParam);
    if (!page) return TRUE;
    control(dlg, L"STATIC", page->head.c_str(), SS_LEFT | SS_NOPREFIX, 7, 7, 238, 18, 100);
    control(dlg, L"EDIT", page->text.c_str(),
            ES_MULTILINE | ES_READONLY | ES_AUTOVSCROLL | WS_VSCROLL | WS_BORDER, 7, 27, 238, 184, 101);
    return TRUE;
}

UINT CALLBACK pageCallback(HWND, UINT msg, LPPROPSHEETPAGEW page) {
    if (msg == PSPCB_RELEASE && page) delete reinterpret_cast<PageContext*>(page->lParam);
    return 1;
}

HPROPSHEETPAGE makeTextPage(const wchar_t* title, const std::wstring& head, const std::wstring& text) {
    // Шаблон живёт, пока загружена DLL: страница создаётся при первом показе.
    static std::vector<WORD> tmpl;
    static std::once_flag once;
    std::call_once(once, [] { tmpl = dialogTemplate(L"Сведения", 252, 218); });

    auto* context = new (std::nothrow) PageContext{head, text};
    if (!context) return nullptr;
    PROPSHEETPAGEW psp{};
    psp.dwSize = sizeof(psp);
    psp.dwFlags = PSP_DLGINDIRECT | PSP_USECALLBACK;
    psp.hInstance = g_module;
    psp.pResource = reinterpret_cast<LPCDLGTEMPLATEW>(tmpl.data());
    psp.pfnDlgProc = textPageProc;
    psp.pfnCallback = pageCallback;
    psp.lParam = reinterpret_cast<LPARAM>(context);
    HPROPSHEETPAGE page = CreatePropertySheetPageW(&psp);
    if (!page) delete context;
    return page;
}

// ── Таблица узла ──────────────────────────────────────────────────────────

//
// Компонент заполняет список по данным из консоли: строки и заголовки.

struct Table {
    std::vector<std::wstring> columns;
    std::vector<std::vector<std::wstring>> cells;
    std::wstring problem;  // почему данных нет (показываем это, а не пустоту)
};

ark::Api& api() {
    static ark::Api instance;
    return instance;
}

std::wstring modeWord(const std::wstring& mode) {
    if (mode == L"NORMAL") return L"работает";
    if (mode == L"LOCKED") return L"заблокирован (нужна фраза)";
    if (mode == L"RECOVERY") return L"чистый инстанс (нужно восстановление)";
    return mode;
}

std::wstring statusWord(const std::wstring& status) {
    if (status == L"OK") return L"готова";
    if (status == L"DEGRADED") return L"с оговорками";
    if (status == L"PARKED") return L"отложена";
    if (status == L"SUSPECT") return L"под сомнением";
    if (status == L"MISSING") return L"пропала";
    if (status == L"IGNORED") return L"исключена";
    if (status == L"DISCOVERED") return L"найдена";
    return status;
}

Table summaryTable() {
    Table t;
    ark::Summary s;
    std::wstring error;
    if (!ark::LoadSummary(api(), s, &error)) {
        t.problem = error;
        return t;
    }
    t.columns = {L"Показатель", L"Значение"};
    t.cells = {
        {L"Версия", s.version},
        {L"Режим", modeWord(s.mode)},
        {L"Панель", s.listen},
        {L"Доступ к панели", s.access},
        {L"Баз под защитой", std::to_wstring(s.protected_count) + L" из " + std::to_wstring(s.total_count)},
        {L"Алертов", std::to_wstring(s.alerts)},
        {L"Хранилища", s.storage},
    };
    return t;
}

Table basesTable() {
    Table t;
    std::vector<ark::BaseRow> bases;
    std::wstring error;
    if (!ark::LoadBases(api(), bases, &error)) {
        t.problem = error;
        return t;
    }
    t.columns = {L"База", L"Состояние", L"Конфигурация", L"Где"};
    for (const auto& b : bases) {
        t.cells.push_back({b.name, statusWord(b.status), b.config, b.coordinate});
    }
    return t;
}

Table pointsTable() {
    Table t;
    std::vector<ark::PointRow> points;
    std::wstring error;
    if (!ark::LoadPoints(api(), L"", points, &error)) {
        t.problem = error;
        return t;
    }
    t.columns = {L"База", L"Когда", L"Проверка", L"Снимок"};
    for (const auto& p : points) {
        t.cells.push_back({p.base_name, p.when, p.verified, p.snapshot});
    }
    return t;
}

Table alertsTable() {
    Table t;
    std::vector<ark::AlertRow> alerts;
    std::wstring error;
    if (!ark::LoadAlerts(api(), alerts, &error)) {
        t.problem = error;
        return t;
    }
    t.columns = {L"Важность", L"База", L"Что случилось", L"Когда"};
    for (const auto& a : alerts) {
        t.cells.push_back({a.severity, a.base_name, a.what, a.when});
    }
    return t;
}

Table tasksTable() {
    Table t;
    std::vector<ark::TaskRow> tasks;
    std::wstring error;
    if (!ark::LoadTasks(api(), tasks, &error)) {
        t.problem = error;
        return t;
    }
    t.columns = {L"База", L"Итог", L"Когда", L"Подробности"};
    for (const auto& row : tasks) {
        t.cells.push_back({row.base_name, row.result, row.when, row.detail});
    }
    return t;
}

// panelUrl — адрес панели из сводки; нет данных — адрес по умолчанию.
std::wstring panelUrl() {
    ark::Summary s;
    std::wstring error;
    if (!ark::LoadSummary(api(), s, &error) || s.listen.empty()) return L"http://127.0.0.1:8787/";
    std::wstring url = L"http://" + s.listen + L"/";
    // 0.0.0.0 — «на всех адресах»: в браузере это localhost.
    const std::wstring any = L"http://0.0.0.0:";
    if (url.rfind(any, 0) == 0) url = L"http://127.0.0.1:" + url.substr(any.size());
    return url;
}

void showError(IConsole* console, const std::wstring& error) {
    if (!console) return;
    int answer = 0;
    console->MessageBoxW(error.c_str(), L"Архикон", MB_OK | MB_ICONERROR, &answer);
}

// writeCsv — выгрузка списка в файл. Разделитель «;» и BOM: так Excel открывает
// файл двойным щелчком и не превращает кириллицу в ромбики.
bool writeCsv(const std::wstring& path, const Table& table, const std::wstring& title) {
    FILE* file = nullptr;
    if (_wfopen_s(&file, path.c_str(), L"wb") != 0 || !file) return false;

    const unsigned char bom[3] = {0xEF, 0xBB, 0xBF};
    fwrite(bom, 1, sizeof(bom), file);

    const auto write_w = [file](const std::wstring& text) {
        const int len = WideCharToMultiByte(CP_UTF8, 0, text.data(), static_cast<int>(text.size()), nullptr, 0, nullptr,
                                            nullptr);
        if (len <= 0) return;
        std::string utf8(static_cast<size_t>(len), '\0');
        WideCharToMultiByte(CP_UTF8, 0, text.data(), static_cast<int>(text.size()), &utf8[0], len, nullptr, nullptr);
        fwrite(utf8.data(), 1, utf8.size(), file);
    };

    // quote — поле в кавычках, если в нём есть разделитель, кавычка или перевод строки.
    const auto quote = [](const std::wstring& field) {
        if (field.find_first_of(L";\"\r\n") == std::wstring::npos) return field;
        std::wstring out = L"\"";
        for (wchar_t c : field) {
            if (c == L'"') out += L"\"\"";
            else out += c;
        }
        out += L"\"";
        return out;
    };

    for (size_t i = 0; i < table.columns.size(); ++i) {
        if (i) write_w(L";");
        write_w(quote(table.columns[i]));
    }
    write_w(L"\r\n");
    for (const auto& row : table.cells) {
        for (size_t i = 0; i < row.size(); ++i) {
            if (i) write_w(L";");
            write_w(quote(row[i]));
        }
        write_w(L"\r\n");
    }
    fclose(file);
    logLine((L"список выгружен в CSV: " + title).c_str());
    return true;
}

// askSavePath — куда сохранять: обычный диалог Windows с именем по умолчанию.
bool askSavePath(HWND owner, const std::wstring& suggested, std::wstring* path) {
    wchar_t file[MAX_PATH] = {};
    wcsncpy_s(file, suggested.c_str(), _TRUNCATE);
    OPENFILENAMEW ofn{};
    ofn.lStructSize = sizeof(ofn);
    ofn.hwndOwner = owner;
    ofn.lpstrFilter = L"CSV (разделитель «;»)\0*.csv\0Все файлы\0*.*\0\0";
    ofn.lpstrFile = file;
    ofn.nMaxFile = MAX_PATH;
    ofn.lpstrDefExt = L"csv";
    ofn.Flags = OFN_OVERWRITEPROMPT | OFN_PATHMUSTEXIST;
    if (!GetSaveFileNameW(&ofn)) return false;
    *path = file;
    return true;
}

Table tableFor(MMC_COOKIE cookie) {
    switch (cookie) {
    case kCookieBases: return basesTable();
    case kCookiePoints: return pointsTable();
    case kCookieAlerts: return alertsTable();
    case kCookieTasks: return tasksTable();
    default: return summaryTable();
    }
}

// nodeText — содержимое страницы свойств: то же, что в списке, но текстом.
std::wstring nodeText(MMC_COOKIE cookie) {
    const Table table = tableFor(cookie);
    if (table.cells.empty()) {
        return table.problem.empty() ? L"Данных нет." : L"Данные не получены: " + table.problem;
    }
    std::wstring text;
    for (const auto& row : table.cells) {
        if (!row.empty()) text += row[0];
        if (row.size() > 1) text += L": " + row[1];
        for (size_t i = 2; i < row.size(); ++i) text += L" · " + row[i];
        text += L"\r\n";
    }
    return text;
}



// ── Пункты меню ───────────────────────────────────────────────────────────

void menuItem(LPCONTEXTMENUCALLBACK menu, long id, const wchar_t* name, const wchar_t* hint, bool enabled) {
    if (!menu) return;
    CONTEXTMENUITEM item{};
    item.strName = const_cast<LPWSTR>(name);
    item.strStatusBarText = const_cast<LPWSTR>(hint);
    item.lCommandID = id;
    item.lInsertionPointID = CCM_INSERTIONPOINTID_PRIMARY_TOP;
    item.fFlags = enabled ? 0 : MF_GRAYED;
    menu->AddItem(&item);
}

void menuSeparator(LPCONTEXTMENUCALLBACK menu) {
    if (!menu) return;
    CONTEXTMENUITEM item{};
    item.lInsertionPointID = CCM_INSERTIONPOINTID_PRIMARY_TOP;
    item.fFlags = MF_SEPARATOR;
    menu->AddItem(&item);
}

// askYesNo — вопрос оператору через окно MMC: действия меняют базу, без
// подтверждения их нельзя.
bool askYesNo(IConsole* console, const wchar_t* text, const wchar_t* caption) {
    if (!console) return false;
    int answer = 0;
    console->MessageBoxW(text, caption, MB_YESNO | MB_ICONQUESTION | MB_DEFBUTTON2, &answer);
    return answer == IDYES;
}

// ── IComponentData ────────────────────────────────────────────────────────


class Component;

class ComponentData final : public IComponentData, public IExtendContextMenu, public IExtendPropertySheet2 {
public:
    ComponentData() {
        ++g_objects;
        registerFormats();
    }

    STDMETHODIMP QueryInterface(REFIID riid, void** ppv) override {
        if (!ppv) return E_POINTER;
        if (riid == IID_IUnknown || riid == ARK_UUIDOF(IComponentData)) {
            *ppv = static_cast<IComponentData*>(this);
        } else if (riid == ARK_UUIDOF(IExtendContextMenu)) {
            *ppv = static_cast<IExtendContextMenu*>(this);
        } else if (riid == ARK_UUIDOF(IExtendPropertySheet2) || riid == ARK_UUIDOF(IExtendPropertySheet)) {
            *ppv = static_cast<IExtendPropertySheet2*>(this);
        } else {
            *ppv = nullptr;
            return E_NOINTERFACE;
        }
        AddRef();
        return S_OK;
    }
    STDMETHODIMP_(ULONG) AddRef() override { return ++refs_; }
    STDMETHODIMP_(ULONG) Release() override {
        const ULONG n = --refs_;
        if (n == 0) delete this;
        return n;
    }

    STDMETHODIMP Initialize(LPUNKNOWN unk) override {
        if (!unk) return E_POINTER;
        registerFormats();
        unk->QueryInterface(ARK_UUIDOF(IConsole2), reinterpret_cast<void**>(&console_));
        unk->QueryInterface(ARK_UUIDOF(IConsoleNameSpace), reinterpret_cast<void**>(&ns_));
        logLine(console_ && ns_ ? L"ComponentData::Initialize — дерево готово"
                                : L"ComponentData::Initialize — нет IConsole2/IConsoleNameSpace");
        if (!console_ || !ns_) return E_NOINTERFACE;
        return S_OK;
    }

    STDMETHODIMP CreateComponent(LPCOMPONENT* out) override;

    STDMETHODIMP Notify(LPDATAOBJECT obj, MMC_NOTIFY_TYPE event, LPARAM arg, LPARAM param) override {
        switch (event) {
        case MMCN_EXPAND:
            if (arg && obj && cookieOf(obj, cookie_) && cookie_.cookie == kCookieRoot) {
                return expandRoot(static_cast<HSCOPEITEM>(param));
            }
            return S_OK;
        case MMCN_REFRESH:
            refreshViews();
            return S_OK;
        case MMCN_ADD_IMAGES:
            // MMC отдаёт список картинок в arg (не в param): заполняем — иначе
            // дерево остаётся со значками папок по умолчанию.
            logLine(L"значки: MMCN_ADD_IMAGES (дерево)");
            setImages(reinterpret_cast<IImageList*>(arg));
            return S_OK;
        default:
            return S_FALSE;
        }
    }

    STDMETHODIMP Destroy() override {
        release(ns_);
        release(console_);
        return S_OK;
    }

    STDMETHODIMP QueryDataObject(MMC_COOKIE cookie, DATA_OBJECT_TYPES type, LPDATAOBJECT* pp) override {
        return newDataObject(cookie, type, pp);
    }

    STDMETHODIMP GetDisplayInfo(SCOPEDATAITEM* item) override {
        if (!item) return E_POINTER;
        if (item->mask & SDI_STR) item->displayname = const_cast<LPOLESTR>(nodeName(item->lParam));
        const int image = static_cast<int>(sectionImage(item->lParam));
        if (item->mask & SDI_IMAGE) item->nImage = image;
        if (item->mask & SDI_OPENIMAGE) item->nOpenImage = image;
        return S_OK;
    }

    STDMETHODIMP CompareObjects(LPDATAOBJECT a, LPDATAOBJECT b) override {
        CookieData x{}, y{};
        if (!cookieOf(a, x) || !cookieOf(b, y)) return E_UNEXPECTED;
        return x.cookie == y.cookie && x.type == y.type ? S_OK : S_FALSE;
    }

    // --- IExtendContextMenu ---

    STDMETHODIMP AddMenuItems(LPDATAOBJECT obj, LPCONTEXTMENUCALLBACK menu, long* allowed) override {
        CookieData d{};
        if (!menu || !allowed || !(*allowed & CCM_INSERTIONALLOWED_TOP)) return S_OK;
        if (!cookieOf(obj, d) || d.type == CCT_RESULT) return S_OK;

        if (d.cookie == kCookieRoot) {
            menuItem(menu, kCmdRefresh, L"Обновить", L"Перечитать данные из службы Архикона", true);
            menuItem(menu, kCmdOpenPanel, L"Открыть панель в браузере",
                     L"Панель управления Архикона в браузере по умолчанию", true);
            return S_OK;
        }
        menuItem(menu, kCmdRefresh, L"Обновить", L"Перечитать данные из службы Архикона", true);
        menuItem(menu, kCmdExportCsv, L"Экспортировать в CSV…",
                 L"Сохранить этот список в файл (Excel открывает без настроек)", true);
        if (d.cookie == kCookieAlerts) {
            menuItem(menu, kCmdAckAll, L"Подтвердить все алерты…",
                     L"Отметить все алерты как увиденные: из списка они не исчезнут", true);
        }
        return S_OK;
    }

    // --- IExtendPropertySheet2 ---

    STDMETHODIMP QueryPagesFor(LPDATAOBJECT obj) override {
        CookieData d{};
        return cookieOf(obj, d) && d.type == CCT_SCOPE ? S_OK : S_FALSE;
    }

    STDMETHODIMP CreatePropertyPages(LPPROPERTYSHEETCALLBACK provider, LONG_PTR handle, LPDATAOBJECT obj) override {
        CookieData d{};
        if (!provider || !cookieOf(obj, d) || d.type != CCT_SCOPE) {
            if (handle) MMCFreeNotifyHandle(handle);
            return S_FALSE;
        }
        const std::wstring head = L"Раздел «" + std::wstring(nodeName(d.cookie)) + L"»";
        HPROPSHEETPAGE page = makeTextPage(L"Сведения", head, nodeText(d.cookie));
        if (!page) {
            if (handle) MMCFreeNotifyHandle(handle);
            return E_FAIL;
        }
        return provider->AddPage(page);
    }

    STDMETHODIMP GetWatermarks(LPDATAOBJECT, HBITMAP* watermark, HBITMAP* header, HPALETTE* palette,
                               BOOL* stretch) override {
        if (watermark) *watermark = nullptr;
        if (header) *header = nullptr;
        if (palette) *palette = nullptr;
        if (stretch) *stretch = FALSE;
        return S_OK;
    }

    STDMETHODIMP Command(long id, LPDATAOBJECT obj) override {
        CookieData d{};
        if (!cookieOf(obj, d)) return S_FALSE;
        switch (id) {
        case kCmdRefresh:
            refreshViews();
            return S_OK;
        case kCmdOpenPanel:
            ShellExecuteW(nullptr, L"open", panelUrl().c_str(), nullptr, nullptr, SW_SHOWNORMAL);
            return S_OK;
        case kCmdExportCsv: {
            const Table table = tableFor(d.cookie);
            if (table.cells.empty()) {
                showError(console_, table.problem.empty() ? L"Список пуст — нечего выгружать"
                                                          : L"Список не получен: " + table.problem);
                return S_FALSE;
            }
            HWND owner = nullptr;
            if (console_) console_->GetMainWindow(&owner);
            std::wstring path;
            const std::wstring suggested = std::wstring(L"Архикон-") + nodeName(d.cookie) + L".csv";
            if (!askSavePath(owner, suggested, &path)) return S_FALSE;
            if (!writeCsv(path, table, nodeName(d.cookie))) {
                showError(console_, L"Не удалось записать файл: " + path);
                return S_FALSE;
            }
            return S_OK;
        }
        case kCmdAckAll: {
            if (!askYesNo(console_, L"Подтвердить все алерты?\n\nОни останутся в списке, но будут отмечены как увиденные.",
                          L"Архикон")) {
                return S_FALSE;
            }
            std::wstring error;
            const bool ok = ark::AckAllAlerts(api(), &error);
            if (!ok) {
                showError(console_, error);
                return S_FALSE;
            }
            refreshViews();
            return S_OK;
        }
        default:
            return S_FALSE;
        }
    }

private:
    ~ComponentData() {
        release(ns_);
        release(console_);
        --g_objects;
    }

    template <class T>
    static void release(T*& p) {
        if (p) {
            static_cast<IUnknown*>(p)->Release();
            p = nullptr;
        }
    }

    void refreshViews() {
        if (!console_) return;
        IDataObject* own = nullptr;
        if (SUCCEEDED(newDataObject(kCookieRoot, CCT_SCOPE, &own))) console_->UpdateAllViews(own, 0, 1);
        if (own) own->Release();
    }

    HRESULT expandRoot(HSCOPEITEM root) {
        if (expanded_) return S_OK;
        expanded_ = true;
        for (MMC_COOKIE i = 1; i <= kSectionCount; ++i) {
            SCOPEDATAITEM item{};
            item.mask = SDI_STR | SDI_PARAM | SDI_IMAGE | SDI_OPENIMAGE | SDI_PARENT | SDI_CHILDREN;
            item.displayname = mmcCallback();
            item.nImage = 0;
            item.nOpenImage = 0;
            item.cChildren = 0;
            item.relativeID = root;
            item.lParam = static_cast<LPARAM>(i);  // cookie узла
            const HRESULT hr = ns_->InsertItem(&item);
            if (FAILED(hr)) {
                wchar_t line[128];
                swprintf_s(line, L"expandRoot: InsertItem(%d) -> 0x%08X", static_cast<int>(i),
                           static_cast<unsigned>(hr));
                logLine(line);
            }
        }
        return S_OK;
    }

    LONG refs_ = 1;
    IConsole2* console_ = nullptr;
    IConsoleNameSpace* ns_ = nullptr;
    CookieData cookie_{};
    bool expanded_ = false;
};

// ── IComponent (правая панель) ────────────────────────────────────────────

class Component final : public IComponent, public IExtendContextMenu {
public:
    Component() { ++g_objects; }

    STDMETHODIMP QueryInterface(REFIID riid, void** ppv) override {
        if (!ppv) return E_POINTER;
        if (riid == IID_IUnknown || riid == ARK_UUIDOF(IComponent)) {
            *ppv = static_cast<IComponent*>(this);
        } else if (riid == ARK_UUIDOF(IExtendContextMenu)) {
            *ppv = static_cast<IExtendContextMenu*>(this);
        } else {
            *ppv = nullptr;
            return E_NOINTERFACE;
        }
        AddRef();
        return S_OK;
    }
    STDMETHODIMP_(ULONG) AddRef() override { return ++refs_; }
    STDMETHODIMP_(ULONG) Release() override {
        const ULONG n = --refs_;
        if (n == 0) delete this;
        return n;
    }

    STDMETHODIMP Initialize(LPCONSOLE con) override {
        if (!con) return E_POINTER;
        con->QueryInterface(ARK_UUIDOF(IConsole2), reinterpret_cast<void**>(&console_));
        con->QueryInterface(ARK_UUIDOF(IResultData), reinterpret_cast<void**>(&result_));
        con->QueryInterface(ARK_UUIDOF(IHeaderCtrl), reinterpret_cast<void**>(&header_));
        logLine(console_ && result_ && header_ ? L"Component::Initialize — список готов"
                                               : L"Component::Initialize — нет IConsole2/IResultData/IHeaderCtrl");
        if (!console_ || !result_ || !header_) return E_NOINTERFACE;
        return S_OK;
    }

    STDMETHODIMP Notify(LPDATAOBJECT obj, MMC_NOTIFY_TYPE event, LPARAM arg, LPARAM) override {
        switch (event) {
        case MMCN_ADD_IMAGES:
            // Именно компонент MMC просит картинки для списка — и именно в arg.
            logLine(L"значки: MMCN_ADD_IMAGES (список)");
            setImages(reinterpret_cast<IImageList*>(arg));
            return S_OK;
        case MMCN_SHOW:
        case MMCN_SELECT:
        case MMCN_REFRESH: {
            CookieData d{};
            if (!obj || !cookieOf(obj, d)) return S_FALSE;
            if (d.type == CCT_RESULT) return S_FALSE;
            cookie_ = d.cookie;
            return showList();
        }
        default:
            return S_FALSE;
        }
    }

    STDMETHODIMP QueryDataObject(MMC_COOKIE cookie, DATA_OBJECT_TYPES type, LPDATAOBJECT* pp) override {
        std::wstring name;
        if (type == CCT_RESULT && cookie >= 0 && static_cast<size_t>(cookie) < table_.cells.size()) {
            name = table_.cells[static_cast<size_t>(cookie)][0];
        }
        return newDataObject(cookie, type, pp, name);
    }

    STDMETHODIMP GetResultViewType(MMC_COOKIE, LPOLESTR* view, long* options) override {
        if (!view || !options) return E_POINTER;
        *view = nullptr;
        *options = MMC_VIEW_OPTIONS_EXCLUDE_SCOPE_ITEMS_FROM_LIST;
        return S_FALSE;
    }

    STDMETHODIMP GetDisplayInfo(RESULTDATAITEM* item) override {
        if (!item) return E_POINTER;
        if (item->bScopeItem) {
            if (item->mask & RDI_STR) item->str = const_cast<LPOLESTR>(nodeName(item->lParam));
            return S_OK;
        }
        const size_t row = static_cast<size_t>(item->lParam);
        if ((item->mask & RDI_STR) && row < table_.cells.size() &&
            static_cast<size_t>(item->nCol) < table_.cells[row].size()) {
            item->str = const_cast<LPOLESTR>(table_.cells[row][item->nCol].c_str());
        }
        if (item->mask & RDI_IMAGE) item->nImage = 0;
        return S_OK;
    }

    STDMETHODIMP CompareObjects(IDataObject* a, IDataObject* b) override {
        CookieData x{}, y{};
        if (!cookieOf(a, x) || !cookieOf(b, y)) return E_UNEXPECTED;
        return x.cookie == y.cookie && x.type == y.type ? S_OK : S_FALSE;
    }

    STDMETHODIMP Destroy(MMC_COOKIE) override { return S_OK; }

    // --- IExtendContextMenu (строки списка) ---

    STDMETHODIMP AddMenuItems(LPDATAOBJECT obj, LPCONTEXTMENUCALLBACK menu, long* allowed) override {
        CookieData d{};
        if (!menu || !allowed || !(*allowed & CCM_INSERTIONALLOWED_VIEW)) return S_OK;
        if (!cookieOf(obj, d) || d.type != CCT_RESULT) return S_OK;
        // Снять копию можно только у базы — в остальных разделах строки не базы.
        if (cookie_ != kCookieBases) return S_OK;
        if (d.cookie < 0 || static_cast<size_t>(d.cookie) >= table_.cells.size()) return S_OK;
        menuItem(menu, kCmdBackupNow, L"Снять копию сейчас",
                 L"Запустить копию этой базы вне расписания", true);
        return S_OK;
    }

    STDMETHODIMP Command(long id, LPDATAOBJECT obj) override {
        CookieData d{};
        if (!cookieOf(obj, d) || d.type != CCT_RESULT) return S_FALSE;
        if (id != kCmdBackupNow) return S_FALSE;
        if (d.cookie < 0 || static_cast<size_t>(d.cookie) >= table_.cells.size() || table_.cells[d.cookie].empty()) {
            return S_FALSE;
        }
        const std::wstring base = table_.cells[d.cookie][0];
        const std::wstring question = L"Снять копию базы «" + base + L"» сейчас?";
        if (!askYesNo(console_, question.c_str(), L"Архикон")) return S_FALSE;

        std::wstring error;
        if (!ark::BackupNow(api(), base, &error)) {
            showError(console_, error);
            return S_FALSE;
        }
        // Копия идёт в службе: список покажет результат после обновления.
        showList();
        return S_OK;
    }

private:
    ~Component() {
        release(console_);
        release(result_);
        release(header_);
        --g_objects;
    }

    template <class T>
    static void release(T*& p) {
        if (p) {
            static_cast<IUnknown*>(p)->Release();
            p = nullptr;
        }
    }

    // showList — список узла. Колонки — при каждом показе: MMC сбрасывает их
    // при смене узла.
    HRESULT showList() {
        result_->DeleteAllRsltItems();
        table_ = tableFor(cookie_);
        if (table_.columns.empty()) {
            // Данных нет — показываем причину, чтобы «пусто» не выглядело как «всё хорошо».
            table_.columns = {L"Почему пусто"};
            table_.cells = {{table_.problem.empty() ? L"данных нет" : table_.problem}};
        }
        // Колонки пересоздаём сами: MMC в этом SDK их не сбрасывает, и на паре
        // MMCN_SHOW + MMCN_SELECT заголовки дублировались. Удаляем ровно столько,
        // сколько добавили (S_FALSE от DeleteColumn — тоже «успех», поэтому цикл
        // «пока успешно» однажды уже повесил консоль).
        for (size_t i = 0; i < columns_; ++i) {
            header_->DeleteColumn(0);
        }
        columns_ = 0;
        for (size_t i = 0; i < table_.columns.size(); ++i) {
            if (SUCCEEDED(header_->InsertColumn(static_cast<int>(i), table_.columns[i].c_str(), LVCFMT_LEFT, 200))) {
                ++columns_;
            }
        }
        if (console_) {
            wchar_t text[160];
            swprintf_s(text, L"%s: строк %zu", nodeName(cookie_), table_.cells.size());
            console_->SetStatusText(text);
        }
        for (size_t i = 0; i < table_.cells.size(); ++i) {
            RESULTDATAITEM item{};
            item.mask = RDI_STR | RDI_IMAGE | RDI_PARAM;
            item.str = mmcCallback();
            item.nImage = 0;
            item.lParam = static_cast<LPARAM>(i);
            result_->InsertItem(&item);
        }
        return S_OK;
    }

    LONG refs_ = 1;
    IConsole2* console_ = nullptr;
    IResultData* result_ = nullptr;
    IHeaderCtrl* header_ = nullptr;
    MMC_COOKIE cookie_ = kCookieRoot;
    size_t columns_ = 0;
    Table table_;
};

STDMETHODIMP ComponentData::CreateComponent(LPCOMPONENT* out) {
    if (!out) return E_POINTER;
    auto* component = new (std::nothrow) Component();
    if (!component) return E_OUTOFMEMORY;
    const HRESULT hr = component->QueryInterface(ARK_UUIDOF(IComponent), reinterpret_cast<void**>(out));
    component->Release();
    return hr;
}

// ── О программе ───────────────────────────────────────────────────────────

class About final : public ISnapinAbout {
public:
    About() { ++g_objects; }

    STDMETHODIMP QueryInterface(REFIID riid, void** ppv) override {
        if (!ppv) return E_POINTER;
        if (riid == IID_IUnknown || riid == ARK_UUIDOF(ISnapinAbout)) {
            *ppv = static_cast<ISnapinAbout*>(this);
            AddRef();
            return S_OK;
        }
        *ppv = nullptr;
        return E_NOINTERFACE;
    }
    STDMETHODIMP_(ULONG) AddRef() override { return ++refs_; }
    STDMETHODIMP_(ULONG) Release() override {
        const ULONG n = --refs_;
        if (n == 0) delete this;
        return n;
    }

    STDMETHODIMP GetSnapinDescription(LPOLESTR* p) override {
        return set(p, L"Резервное копирование баз 1С: копии, проверка восстановлением, неизменяемые копии.");
    }
    STDMETHODIMP GetProvider(LPOLESTR* p) override { return set(p, kProvider); }
    STDMETHODIMP GetSnapinVersion(LPOLESTR* p) override { return set(p, kVersion); }
    STDMETHODIMP GetSnapinImage(HICON* icon) override {
        if (!icon) return E_POINTER;
        // Значок живёт, пока загружена DLL: MMC пользуется им и после освобождения About.
        static HICON big = static_cast<HICON>(LoadImageW(g_module, MAKEINTRESOURCEW(1), IMAGE_ICON, 32, 32, 0));
        *icon = big;
        return big ? S_OK : E_FAIL;
    }
    STDMETHODIMP GetStaticFolderImage(HBITMAP* sm, HBITMAP* smOpen, HBITMAP* lg, COLORREF* mask) override {
        if (!sm || !smOpen || !lg || !mask) return E_POINTER;
        // Внимание: small/large — макросы rpcndr.h (char/long): такие имена
        // переменных MSVC не примет.
        static HBITMAP smallBmp = singleImage(kImgRoot, 16);
        static HBITMAP largeBmp = singleImage(kImgRoot, 32);
        *sm = *smOpen = smallBmp;
        *lg = largeBmp;
        *mask = kMask;
        return S_OK;
    }

private:
    ~About() { --g_objects; }

    static HRESULT set(LPOLESTR* p, const wchar_t* text) {
        if (!p) return E_POINTER;
        const size_t bytes = (wcslen(text) + 1) * sizeof(wchar_t);
        *p = static_cast<LPOLESTR>(CoTaskMemAlloc(bytes));
        if (!*p) return E_OUTOFMEMORY;
        memcpy(*p, text, bytes);
        return S_OK;
    }

    LONG refs_ = 1;
};

// ── Фабрика классов ───────────────────────────────────────────────────────

template <class T>
class Factory final : public IClassFactory {
public:
    STDMETHODIMP QueryInterface(REFIID riid, void** ppv) override {
        if (!ppv) return E_POINTER;
        if (riid == IID_IUnknown || riid == IID_IClassFactory) {
            *ppv = static_cast<IClassFactory*>(this);
            return S_OK;
        }
        *ppv = nullptr;
        return E_NOINTERFACE;
    }
    STDMETHODIMP_(ULONG) AddRef() override { return 2; }
    STDMETHODIMP_(ULONG) Release() override { return 1; }

    STDMETHODIMP CreateInstance(IUnknown* outer, REFIID riid, void** ppv) override {
        if (!ppv) return E_POINTER;
        *ppv = nullptr;
        if (outer) return CLASS_E_NOAGGREGATION;
        T* obj = new (std::nothrow) T();
        if (!obj) return E_OUTOFMEMORY;
        const HRESULT hr = obj->QueryInterface(riid, ppv);
        obj->Release();
        return hr;
    }
    STDMETHODIMP LockServer(BOOL lock) override {
        lock ? InterlockedIncrement(&g_objects) : InterlockedDecrement(&g_objects);
        return S_OK;
    }
};

// ── Регистрация ───────────────────────────────────────────────────────────

std::wstring guidText(const GUID& guid) {
    wchar_t buf[40];
    swprintf_s(buf, L"{%08X-%04X-%04X-%02X%02X-%02X%02X%02X%02X%02X%02X}", guid.Data1, guid.Data2, guid.Data3,
               guid.Data4[0], guid.Data4[1], guid.Data4[2], guid.Data4[3], guid.Data4[4], guid.Data4[5],
               guid.Data4[6], guid.Data4[7]);
    return buf;
}

bool setValue(const std::wstring& path, const wchar_t* name, const std::wstring& value) {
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

bool registerClass(REFCLSID clsid, const wchar_t* name, const std::wstring& dll) {
    const std::wstring key = L"SOFTWARE\\Classes\\CLSID\\" + guidText(clsid);
    return setValue(key, nullptr, name) && setValue(key + L"\\InprocServer32", nullptr, dll) &&
           setValue(key + L"\\InprocServer32", L"ThreadingModel", L"Apartment");
}

} // namespace

// ── Экспорт ───────────────────────────────────────────────────────────────

STDAPI DllGetClassObject(REFCLSID clsid, REFIID riid, LPVOID* ppv) {
    if (!ppv) return E_POINTER;
    *ppv = nullptr;
    if (clsid == CLSID_Snapin) {
        static Factory<ComponentData> factory;
        return factory.QueryInterface(riid, ppv);
    }
    if (clsid == CLSID_About) {
        static Factory<About> factory;
        return factory.QueryInterface(riid, ppv);
    }
    return CLASS_E_CLASSNOTAVAILABLE;
}

STDAPI DllCanUnloadNow() { return g_objects == 0 ? S_OK : S_FALSE; }

STDAPI DllRegisterServer() {
    wchar_t path[MAX_PATH] = {};
    if (GetModuleFileNameW(g_module, path, MAX_PATH) == 0) return E_FAIL;
    const std::wstring dll = path;
    const std::wstring snapin = L"SOFTWARE\\Microsoft\\MMC\\SnapIns\\" + guidText(CLSID_Snapin);

    bool ok = registerClass(CLSID_Snapin, L"Архикон — оснастка MMC", dll) &&
              registerClass(CLSID_About, L"Архикон — о программе", dll) &&
              setValue(snapin, L"NameString", kSnapinName) && setValue(snapin, L"About", guidText(CLSID_About)) &&
              setValue(snapin, L"Provider", kProvider) && setValue(snapin, L"Version", kVersion) &&
              setValue(snapin + L"\\StandAlone", nullptr, L"");

    // Типы узлов: без них MMC не принимает дерево.
    const GUID types[] = {kNodeRoot, kNodeSummary, kNodeBases, kNodePoints, kNodeAlerts, kNodeTasks};
    for (const GUID& type : types) {
        const std::wstring text = guidText(type);
        ok = setValue(snapin + L"\\NodeTypes\\" + text, nullptr, L"") && ok;
        ok = setValue(L"SOFTWARE\\Microsoft\\MMC\\NodeTypes\\" + text, nullptr, kSnapinName) && ok;
    }
    return ok ? S_OK : SELFREG_E_CLASS;
}

STDAPI DllUnregisterServer() {
    const GUID types[] = {kNodeRoot, kNodeSummary, kNodeBases, kNodePoints, kNodeAlerts, kNodeTasks};
    for (const GUID& type : types) {
        RegDeleteTreeW(HKEY_LOCAL_MACHINE, (L"SOFTWARE\\Microsoft\\MMC\\NodeTypes\\" + guidText(type)).c_str());
    }
    RegDeleteTreeW(HKEY_LOCAL_MACHINE, (L"SOFTWARE\\Microsoft\\MMC\\SnapIns\\" + guidText(CLSID_Snapin)).c_str());
    RegDeleteTreeW(HKEY_LOCAL_MACHINE, (L"SOFTWARE\\Classes\\CLSID\\" + guidText(CLSID_Snapin)).c_str());
    RegDeleteTreeW(HKEY_LOCAL_MACHINE, (L"SOFTWARE\\Classes\\CLSID\\" + guidText(CLSID_About)).c_str());
    return S_OK;
}

BOOL WINAPI DllMain(HINSTANCE instance, DWORD reason, LPVOID) {
    if (reason == DLL_PROCESS_ATTACH) {
        g_module = instance;
        DisableThreadLibraryCalls(instance);
    }
    return TRUE;
}
