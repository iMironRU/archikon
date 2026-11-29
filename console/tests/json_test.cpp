// Тест разбора JSON: консоль отдаёт UTF-8 с кириллицей и вложенными объектами,
// и ошибка здесь означает пустые списки в оснастке — то есть «ничего не нашлось»
// вместо реальной картины.
#include <windows.h>

#include <cstdio>
#include <string>

#include "json.h"

namespace {

int g_failures = 0;

void Check(bool ok, const char* what) {
    if (!ok) {
        std::printf("FAIL: %s\n", what);
        ++g_failures;
    }
}

void TestStatusShape() {
    const char* text =
        "{\"state\":{\"mode\":\"NORMAL\",\"version\":\"0.1.36\"},"
        "\"sources\":[{\"name\":\"Колос\",\"status\":\"OK\"},{\"name\":\"Прайм ЗУП\",\"status\":\"DEGRADED\"}],"
        "\"alerts\":[{\"id\":\"a1\",\"severity\":\"HIGH\"}],"
        "\"destinations\":[{\"name\":\"s3-nas\",\"space\":{\"free_bytes\":1493616604594,\"total_bytes\":1717986918400}}],"
        "\"remote_access\":{\"enabled\":true,\"allow\":[\"192.168.78.253\"],\"listen\":\"0.0.0.0:8787\"}}";

    std::string error;
    ark::JsonValue v = ark::JsonValue::Parse(text, &error);
    Check(error.empty(), "разбор status прошёл без ошибки");
    Check(v.Get("state").Get("version").Str() == L"0.1.36", "версия разобрана");
    Check(v.Get("sources").Size() == 2, "две базы");
    Check(v.Get("sources").At(0).Get("name").Str() == L"Колос", "кириллица в UTF-8");
    Check(v.Get("sources").At(1).Get("status").Str() == L"DEGRADED", "статус второй базы");
    Check(v.Get("remote_access").Get("enabled").Bool(), "флаг доступа");
    Check(v.Get("destinations").At(0).Get("space").Get("free_bytes").NumText() == L"1493616604594",
          "большое число без потери точности");
}

void TestEscapesAndSurrogates() {
    const char* text = "{\"name\":\"a\\\"b\\\\c\",\"emoji\":\"\\uD83D\\uDE00\",\"empty\":\"\"}";
    std::string error;
    ark::JsonValue v = ark::JsonValue::Parse(text, &error);
    Check(error.empty(), "escape-последовательности разобраны");
    Check(v.Get("name").Str() == L"a\"b\\c", "кавычка и слэш");
    Check(v.Get("emoji").Str().size() == 2, "суррогатная пара — два wchar");
    Check(v.Get("empty").Str().empty(), "пустая строка");
}

void TestBrokenInput() {
    std::string error;
    ark::JsonValue v = ark::JsonValue::Parse("{\"a\":", &error);
    Check(!error.empty(), "оборванный JSON — ошибка, а не тишина");
    (void)v;

    error.clear();
    ark::JsonValue v2 = ark::JsonValue::Parse("[1,2", &error);
    Check(!error.empty(), "незакрытый массив — ошибка");
    (void)v2;
}

void TestMissingKeys() {
    std::string error;
    ark::JsonValue v = ark::JsonValue::Parse("{\"a\":1}", &error);
    Check(v.Get("nope").IsNull(), "отсутствующий ключ — Null, а не падение");
    Check(!v.Has("nope"), "Has отвечает отрицательно");
}

} // namespace

int main() {
    TestStatusShape();
    TestEscapesAndSurrogates();
    TestBrokenInput();
    TestMissingKeys();

    if (g_failures == 0) {
        std::printf("json_test: всё хорошо\n");
        return 0;
    }
    std::printf("json_test: ошибок %d\n", g_failures);
    return 1;
}
