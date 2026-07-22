// Package crypto — envelope-шифрование артефактов и ключевой материал инстанса.
//
// Основание: archikon.md §12.1–12.2, инв. 27.
//
// Схема: passphrase → KEK → мастер-ключ → DEK каждой точки. DEK лежит в
// регистре КлючиТочек, а не в артефакте и не в meta.yml — иначе ротация
// мастер-ключа требовала бы перезаписи WORM-объекта, что невозможно.
//
// Следствие для DR: утёкший бакет бесполезен без passphrase и регистра ключей,
// но и восстановление требует их обоих.
package crypto

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Формат потока. Версия в заголовке — чтобы сменить схему, не гадая по длине.
const (
	streamMagic  = "ARCHIKON-STREAM-1"
	nonceSize    = 12
	prefixSize   = 4 // случайный префикс nonce; остальные 8 байт — счётчик чанка
	keySize      = 32
	defaultChunk = 1 << 20 // 1 МиБ: компромисс между накладными расходами и памятью
	maxChunkSize = 1 << 26 // защита от заголовка, требующего гигабайтный буфер
	tagOverhead  = 16
)

// Метки чанка. Финальный помечен отдельно, поэтому обрезанный файл не выдать
// за целый: расшифровка последнего прочитанного чанка не сойдётся.
const (
	chunkNormal byte = 0
	chunkFinal  byte = 1
)

var (
	ErrBadKeySize  = errors.New("ключ должен быть 32 байта")
	ErrNotArchikon = errors.New("поток не похож на артефакт Архикона")
	ErrTruncated   = errors.New("поток оборван: финальный чанк отсутствует")
	ErrChunkTooBig = errors.New("в заголовке неправдоподобный размер чанка")
)

// SealWriter шифрует поток чанками AES-256-GCM.
//
// Возвращённый writer обязателен к закрытию: финальный чанк пишется в Close,
// и без него поток считается оборванным. Это осознанно — ровно так ловится
// артефакт, недописанный из-за падения задачи.
func SealWriter(w io.Writer, dek []byte) (io.WriteCloser, error) {
	aead, err := newAEAD(dek)
	if err != nil {
		return nil, err
	}

	var prefix [prefixSize]byte
	if _, err := rand.Read(prefix[:]); err != nil {
		return nil, fmt.Errorf("сгенерировать префикс nonce: %w", err)
	}

	header := make([]byte, 0, len(streamMagic)+prefixSize+4)
	header = append(header, streamMagic...)
	header = append(header, prefix[:]...)
	header = binary.BigEndian.AppendUint32(header, defaultChunk)
	if _, err := w.Write(header); err != nil {
		return nil, fmt.Errorf("записать заголовок потока: %w", err)
	}

	return &sealer{
		w:      w,
		aead:   aead,
		prefix: prefix,
		buf:    make([]byte, 0, defaultChunk),
	}, nil
}

type sealer struct {
	w       io.Writer
	aead    cipher.AEAD
	prefix  [prefixSize]byte
	buf     []byte
	counter uint64
	closed  bool
}

func (s *sealer) Write(p []byte) (int, error) {
	if s.closed {
		return 0, errors.New("запись в закрытый поток")
	}
	written := 0
	for len(p) > 0 {
		free := defaultChunk - len(s.buf)
		take := min(free, len(p))
		s.buf = append(s.buf, p[:take]...)
		p = p[take:]
		written += take

		if len(s.buf) == defaultChunk {
			if err := s.flush(chunkNormal); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

func (s *sealer) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	// Финальный чанк пишется всегда, даже пустой: он и есть отметка
	// «поток дописан до конца».
	return s.flush(chunkFinal)
}

func (s *sealer) flush(kind byte) error {
	nonce := makeNonce(s.prefix, s.counter)
	sealed := s.aead.Seal(nil, nonce, s.buf, []byte{kind})
	if _, err := s.w.Write(sealed); err != nil {
		return fmt.Errorf("записать чанк %d: %w", s.counter, err)
	}
	s.counter++
	s.buf = s.buf[:0]
	return nil
}

// OpenReader расшифровывает поток, созданный SealWriter.
//
// Порча или обрезка вылезут при чтении: у каждого чанка своя метка
// подлинности, а у последнего — отдельный признак финальности.
func OpenReader(r io.Reader, dek []byte) (io.Reader, error) {
	aead, err := newAEAD(dek)
	if err != nil {
		return nil, err
	}

	br := bufio.NewReaderSize(r, defaultChunk+tagOverhead+1)

	header := make([]byte, len(streamMagic)+prefixSize+4)
	if _, err := io.ReadFull(br, header); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotArchikon, err)
	}
	if string(header[:len(streamMagic)]) != streamMagic {
		return nil, ErrNotArchikon
	}

	var prefix [prefixSize]byte
	copy(prefix[:], header[len(streamMagic):len(streamMagic)+prefixSize])
	chunkSize := binary.BigEndian.Uint32(header[len(streamMagic)+prefixSize:])
	if chunkSize == 0 || chunkSize > maxChunkSize {
		return nil, fmt.Errorf("%w: %d", ErrChunkTooBig, chunkSize)
	}

	return &opener{
		r:         br,
		aead:      aead,
		prefix:    prefix,
		chunkSize: int(chunkSize),
	}, nil
}

type opener struct {
	r         *bufio.Reader
	aead      cipher.AEAD
	prefix    [prefixSize]byte
	chunkSize int
	counter   uint64
	plain     []byte
	done      bool
	err       error
}

func (o *opener) Read(p []byte) (int, error) {
	for len(o.plain) == 0 {
		if o.err != nil {
			return 0, o.err
		}
		if o.done {
			return 0, io.EOF
		}
		if err := o.next(); err != nil {
			o.err = err
			return 0, err
		}
	}
	n := copy(p, o.plain)
	o.plain = o.plain[n:]
	return n, nil
}

func (o *opener) next() error {
	full := o.chunkSize + tagOverhead
	buf := make([]byte, full)

	n, err := io.ReadFull(o.r, buf)
	switch {
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		// Данные кончились раньше полного чанка — значит, это последний.
		buf = buf[:n]
	case err != nil:
		return fmt.Errorf("прочитать чанк %d: %w", o.counter, err)
	}

	// Полный чанк может быть и последним: заглядываем вперёд.
	isFinal := len(buf) < full
	if !isFinal {
		if _, peekErr := o.r.Peek(1); errors.Is(peekErr, io.EOF) {
			isFinal = true
		}
	}
	if len(buf) < tagOverhead {
		return ErrTruncated
	}

	kind := chunkNormal
	if isFinal {
		kind = chunkFinal
	}
	nonce := makeNonce(o.prefix, o.counter)
	plain, err := o.aead.Open(nil, nonce, buf, []byte{kind})
	if err != nil {
		if isFinal {
			// Последний прочитанный чанк не помечен финальным — файл обрезан,
			// а не просто побит.
			if _, retryErr := o.aead.Open(nil, nonce, buf, []byte{chunkNormal}); retryErr == nil {
				return ErrTruncated
			}
		}
		return fmt.Errorf("чанк %d не проходит проверку подлинности: %w", o.counter, err)
	}

	o.counter++
	o.plain = plain
	o.done = isFinal
	return nil
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	if len(key) != keySize {
		return nil, fmt.Errorf("%w: получено %d", ErrBadKeySize, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("создать шифр: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("создать AEAD: %w", err)
	}
	return aead, nil
}

// makeNonce — случайный префикс плюс номер чанка. Пара (ключ, nonce) не
// повторяется: DEK уникален для точки, счётчик — внутри потока.
func makeNonce(prefix [prefixSize]byte, counter uint64) []byte {
	nonce := make([]byte, nonceSize)
	copy(nonce, prefix[:])
	binary.BigEndian.PutUint64(nonce[prefixSize:], counter)
	return nonce
}
