// Минимальный JSON-разбор для оснастки: нужен только чтение ответов archikon.
//
// Своя реализация, а не сторонняя библиотека: зависимостей в оснастке MMC нет и
// не должно быть — ставится на сервер заказчика без интернета и без NuGet.
#pragma once

#include <map>
#include <memory>
#include <string>
#include <vector>

namespace ark {

class JsonValue {
public:
    enum class Kind { Null, Bool, Number, String, Array, Object };

    JsonValue() = default;

    static JsonValue Parse(const std::string& text, std::string* error);

    Kind kind() const { return kind_; }
    bool IsNull() const { return kind_ == Kind::Null; }
    bool IsArray() const { return kind_ == Kind::Array; }
    bool IsObject() const { return kind_ == Kind::Object; }

    // Строки и числа отдаём как текст: оснастка показывает их как есть.
    std::wstring Str() const;
    std::wstring NumText() const;
    double Number() const { return number_; }
    bool Bool() const { return bool_; }

    size_t Size() const { return array_.size(); }
    const JsonValue& At(size_t index) const;

    // Object: значение по ключу; отсутствие ключа — Null-значение.
    const JsonValue& Get(const std::string& key) const;
    bool Has(const std::string& key) const;

    const std::vector<JsonValue>& Items() const { return array_; }
    const std::map<std::string, JsonValue>& Fields() const { return object_; }

    static const JsonValue& NullValue();

private:
    Kind kind_ = Kind::Null;
    bool bool_ = false;
    double number_ = 0;
    std::wstring string_;
    std::string number_text_;
    std::vector<JsonValue> array_;
    std::map<std::string, JsonValue> object_;

    friend class JsonParser;
};

} // namespace ark
