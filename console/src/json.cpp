#include "json.h"

#include <windows.h>

#include <cctype>
#include <cstdlib>
#include <cstring>
#include <sstream>

namespace ark {

namespace {

// UTF-8 → UTF-16: оснастка работает с wide-строками, API отдаёт UTF-8.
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

void AppendCodepoint(std::string& out, unsigned int cp) {
    if (cp < 0x80) {
        out.push_back(static_cast<char>(cp));
    } else if (cp < 0x800) {
        out.push_back(static_cast<char>(0xC0 | (cp >> 6)));
        out.push_back(static_cast<char>(0x80 | (cp & 0x3F)));
    } else if (cp < 0x10000) {
        out.push_back(static_cast<char>(0xE0 | (cp >> 12)));
        out.push_back(static_cast<char>(0x80 | ((cp >> 6) & 0x3F)));
        out.push_back(static_cast<char>(0x80 | (cp & 0x3F)));
    } else {
        out.push_back(static_cast<char>(0xF0 | (cp >> 18)));
        out.push_back(static_cast<char>(0x80 | ((cp >> 12) & 0x3F)));
        out.push_back(static_cast<char>(0x80 | ((cp >> 6) & 0x3F)));
        out.push_back(static_cast<char>(0x80 | (cp & 0x3F)));
    }
}

} // namespace

class JsonParser {
public:
    JsonParser(const std::string& text, std::string* error) : text_(text), error_(error) {}

    bool Parse(JsonValue& out) {
        SkipWs();
        if (!ParseValue(out)) return false;
        SkipWs();
        if (pos_ != text_.size()) return Fail("лишние символы после значения");
        return true;
    }

private:
    bool Fail(const char* what) {
        if (error_) {
            std::ostringstream os;
            os << what << " (позиция " << pos_ << ")";
            *error_ = os.str();
        }
        return false;
    }

    void SkipWs() {
        while (pos_ < text_.size()) {
            const char c = text_[pos_];
            if (c == ' ' || c == '\t' || c == '\r' || c == '\n') {
                ++pos_;
            } else {
                break;
            }
        }
    }

    bool ParseValue(JsonValue& out) {
        SkipWs();
        if (pos_ >= text_.size()) return Fail("неожиданный конец");
        const char c = text_[pos_];
        switch (c) {
        case '{': return ParseObject(out);
        case '[': return ParseArray(out);
        case '"': return ParseString(out);
        case 't': return ParseLiteral("true", out, true);
        case 'f': return ParseLiteral("false", out, false);
        case 'n': return ParseNull(out);
        default: return ParseNumber(out);
        }
    }

    bool ParseLiteral(const char* lit, JsonValue& out, bool value) {
        const size_t n = strlen(lit);
        if (text_.compare(pos_, n, lit) != 0) return Fail("неверный литерал");
        pos_ += n;
        out.kind_ = JsonValue::Kind::Bool;
        out.bool_ = value;
        return true;
    }

    bool ParseNull(JsonValue& out) {
        if (text_.compare(pos_, 4, "null") != 0) return Fail("неверный литерал");
        pos_ += 4;
        out = JsonValue();
        return true;
    }

    bool ParseNumber(JsonValue& out) {
        const size_t start = pos_;
        while (pos_ < text_.size()) {
            const char c = text_[pos_];
            if (c == '-' || c == '+' || c == '.' || c == 'e' || c == 'E' || (c >= '0' && c <= '9')) {
                ++pos_;
            } else {
                break;
            }
        }
        if (start == pos_) return Fail("ожидалось значение");
        out.kind_ = JsonValue::Kind::Number;
        out.number_text_ = text_.substr(start, pos_ - start);
        out.number_ = std::atof(out.number_text_.c_str());
        return true;
    }

    bool ParseString(JsonValue& out) {
        if (text_[pos_] != '"') return Fail("ожидалась строка");
        ++pos_;
        std::string raw;
        while (pos_ < text_.size() && text_[pos_] != '"') {
            char c = text_[pos_++];
            if (c != '\\') {
                raw.push_back(c);
                continue;
            }
            if (pos_ >= text_.size()) return Fail("оборванный escape");
            const char esc = text_[pos_++];
            switch (esc) {
            case '"': raw.push_back('"'); break;
            case '\\': raw.push_back('\\'); break;
            case '/': raw.push_back('/'); break;
            case 'b': raw.push_back('\b'); break;
            case 'f': raw.push_back('\f'); break;
            case 'n': raw.push_back('\n'); break;
            case 'r': raw.push_back('\r'); break;
            case 't': raw.push_back('\t'); break;
            case 'u': {
                if (pos_ + 4 > text_.size()) return Fail("короткий \\u");
                unsigned int cp = static_cast<unsigned int>(std::strtoul(text_.substr(pos_, 4).c_str(), nullptr, 16));
                pos_ += 4;
                // Суррогатная пара: собираем обе половины.
                if (cp >= 0xD800 && cp <= 0xDBFF && pos_ + 6 <= text_.size() &&
                    text_[pos_] == '\\' && text_[pos_ + 1] == 'u') {
                    unsigned int lo = static_cast<unsigned int>(std::strtoul(text_.substr(pos_ + 2, 4).c_str(), nullptr, 16));
                    if (lo >= 0xDC00 && lo <= 0xDFFF) {
                        pos_ += 6;
                        cp = 0x10000 + ((cp - 0xD800) << 10) + (lo - 0xDC00);
                    }
                }
                AppendCodepoint(raw, cp);
                break;
            }
            default: return Fail("неизвестный escape");
            }
        }
        if (pos_ >= text_.size()) return Fail("строка не закрыта");
        ++pos_;
        out.kind_ = JsonValue::Kind::String;
        out.string_ = Utf8ToWide(raw);
        return true;
    }

    bool ParseArray(JsonValue& out) {
        ++pos_; // [
        out.kind_ = JsonValue::Kind::Array;
        SkipWs();
        if (pos_ < text_.size() && text_[pos_] == ']') {
            ++pos_;
            return true;
        }
        while (true) {
            JsonValue item;
            if (!ParseValue(item)) return false;
            out.array_.push_back(std::move(item));
            SkipWs();
            if (pos_ >= text_.size()) return Fail("массив не закрыт");
            if (text_[pos_] == ',') {
                ++pos_;
                continue;
            }
            if (text_[pos_] == ']') {
                ++pos_;
                return true;
            }
            return Fail("ожидалось , или ]");
        }
    }

    bool ParseObject(JsonValue& out) {
        ++pos_; // {
        out.kind_ = JsonValue::Kind::Object;
        SkipWs();
        if (pos_ < text_.size() && text_[pos_] == '}') {
            ++pos_;
            return true;
        }
        while (true) {
            JsonValue key;
            if (!ParseString(key)) return false;
            const std::string name = WideToUtf8(key.string_);
            SkipWs();
            if (pos_ >= text_.size() || text_[pos_] != ':') return Fail("ожидалось :");
            ++pos_;
            JsonValue value;
            if (!ParseValue(value)) return false;
            out.object_[name] = std::move(value);
            SkipWs();
            if (pos_ >= text_.size()) return Fail("объект не закрыт");
            if (text_[pos_] == ',') {
                ++pos_;
                SkipWs();
                continue;
            }
            if (text_[pos_] == '}') {
                ++pos_;
                return true;
            }
            return Fail("ожидалось , или }");
        }
    }

    const std::string& text_;
    size_t pos_ = 0;
    std::string* error_;
};

JsonValue JsonValue::Parse(const std::string& text, std::string* error) {
    JsonValue out;
    JsonParser parser(text, error);
    if (!parser.Parse(out)) return JsonValue();
    return out;
}

const JsonValue& JsonValue::NullValue() {
    static const JsonValue null_value;
    return null_value;
}

std::wstring JsonValue::Str() const {
    switch (kind_) {
    case Kind::String: return string_;
    case Kind::Number: return NumText();
    case Kind::Bool: return bool_ ? L"да" : L"нет";
    default: return L"";
    }
}

std::wstring JsonValue::NumText() const {
    if (kind_ != Kind::Number) return L"";
    // Целые без дробной части показываем как целые: «44», а не «44.000000».
    const bool is_int = number_text_.find_first_of(".eE") == std::string::npos;
    if (is_int) {
        std::wstring out;
        for (char c : number_text_) out.push_back(static_cast<wchar_t>(c));
        return out;
    }
    wchar_t buf[64];
    swprintf_s(buf, L"%.2f", number_);
    return buf;
}

const JsonValue& JsonValue::At(size_t index) const {
    if (kind_ != Kind::Array || index >= array_.size()) return NullValue();
    return array_[index];
}

const JsonValue& JsonValue::Get(const std::string& key) const {
    if (kind_ != Kind::Object) return NullValue();
    auto it = object_.find(key);
    return it == object_.end() ? NullValue() : it->second;
}

bool JsonValue::Has(const std::string& key) const {
    return kind_ == Kind::Object && object_.find(key) != object_.end();
}

} // namespace ark
