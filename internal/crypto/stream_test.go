package crypto

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"testing"
)

func testKey(t *testing.T) []byte {
	t.Helper()
	key := make([]byte, keySize)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	return key
}

func seal(t *testing.T, key, plain []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w, err := SealWriter(&out, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func open(t *testing.T, key, sealed []byte) ([]byte, error) {
	t.Helper()
	r, err := OpenReader(bytes.NewReader(sealed), key)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

func TestRoundTripSizes(t *testing.T) {
	key := testKey(t)
	sizes := []int{0, 1, 1024, defaultChunk - 1, defaultChunk, defaultChunk + 1, 3*defaultChunk + 17}

	for _, size := range sizes {
		plain := make([]byte, size)
		if _, err := rand.Read(plain); err != nil {
			t.Fatal(err)
		}
		got, err := open(t, key, seal(t, key, plain))
		if err != nil {
			t.Fatalf("размер %d: %v", size, err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("размер %d: расшифровка не совпала", size)
		}
	}
}

// Утёкший бакет бесполезен: шифротекст не должен содержать исходных данных.
func TestCiphertextHidesPlaintext(t *testing.T) {
	key := testKey(t)
	plain := bytes.Repeat([]byte("персональные данные "), 100)
	sealed := seal(t, key, plain)

	if bytes.Contains(sealed, []byte("персональные данные")) {
		t.Fatal("исходный текст виден в шифротексте")
	}
	if len(sealed) <= len(plain) {
		t.Fatalf("шифротекст %d не длиннее открытого %d — где метки подлинности?", len(sealed), len(plain))
	}
}

func TestWrongKeyRefused(t *testing.T) {
	sealed := seal(t, testKey(t), []byte("копия базы"))
	if _, err := open(t, testKey(t), sealed); err == nil {
		t.Fatal("поток открылся чужим ключом")
	}
}

func TestTamperedChunkDetected(t *testing.T) {
	key := testKey(t)
	sealed := seal(t, key, bytes.Repeat([]byte("данные"), 1000))

	// Портим байт в середине данных, не трогая заголовок.
	sealed[len(sealed)/2] ^= 0xff

	if _, err := open(t, key, sealed); err == nil {
		t.Fatal("подмена данных не замечена")
	}
}

// Обрезанный артефакт не должен выглядеть как целый: иначе restore тихо
// восстановит половину базы.
func TestTruncationDetected(t *testing.T) {
	key := testKey(t)
	plain := make([]byte, 3*defaultChunk)
	if _, err := rand.Read(plain); err != nil {
		t.Fatal(err)
	}
	sealed := seal(t, key, plain)

	// Обрыв ровно по границе чанка — самый коварный случай: прочитанный чанк
	// целен и проходит проверку, не хватает только признака финальности.
	headerLen := len(streamMagic) + prefixSize + 4
	cut := headerLen + defaultChunk + tagOverhead
	_, err := open(t, key, sealed[:cut])
	if !errors.Is(err, ErrTruncated) {
		t.Fatalf("обрыв по границе чанка не пойман: %v", err)
	}

	// Обрыв в середине чанка проверку тоже не проходит — отличить порчу от
	// обрезки там уже нельзя, но и выдать половину базы за целую не выйдет.
	if _, err := open(t, key, sealed[:cut-100]); err == nil {
		t.Fatal("обрыв в середине чанка не пойман")
	}

	if _, err := open(t, key, sealed[:len(sealed)-10]); err == nil {
		t.Fatal("обрыв в последнем чанке не пойман")
	}
}

func TestForeignStreamRejected(t *testing.T) {
	key := testKey(t)
	if _, err := open(t, key, []byte("просто файл, не наш")); !errors.Is(err, ErrNotArchikon) {
		t.Fatalf("чужой поток принят: %v", err)
	}
	if _, err := open(t, key, nil); !errors.Is(err, ErrNotArchikon) {
		t.Fatalf("пустой поток принят: %v", err)
	}
}

func TestBadKeySizeRefused(t *testing.T) {
	if _, err := SealWriter(io.Discard, []byte("короткий")); !errors.Is(err, ErrBadKeySize) {
		t.Fatalf("короткий ключ принят: %v", err)
	}
}

// Каждый поток шифруется своим nonce-префиксом: одинаковые данные под одним
// ключом не дают одинаковый шифротекст.
func TestStreamsDifferByNonce(t *testing.T) {
	key := testKey(t)
	plain := []byte("одинаковое содержимое")
	if bytes.Equal(seal(t, key, plain), seal(t, key, plain)) {
		t.Fatal("два потока совпали побайтно")
	}
}

// Незакрытый writer означает недописанный артефакт — и открываться он не должен.
func TestUnclosedStreamIsIncomplete(t *testing.T) {
	key := testKey(t)
	var out bytes.Buffer
	w, err := SealWriter(&out, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(bytes.Repeat([]byte("x"), 2*defaultChunk)); err != nil {
		t.Fatal(err)
	}
	// Close не зовём: имитируем упавшую задачу.

	if _, err := open(t, key, out.Bytes()); err == nil {
		t.Fatal("недописанный поток открылся как целый")
	}
}
