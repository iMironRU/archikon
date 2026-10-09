// Package ftp — плагин-назначение FTP и FTPS: сетевые хранилища, роутеры и
// хостинги, где кроме FTP ничего нет.
//
// Основание: archikon.md §9.1–9.2, design-doc §4.2, §0.1 (v1.20).
//
// Ключ для плагина непрозрачен (инв. 24): плагин лишь приписывает к нему
// базовый каталог назначения и следит, чтобы ключ был в канонической форме.
//
// Каждый вызов ядра — своё подключение: FTP-сессия не выдерживает двух
// передач сразу, а держать её открытой между вызовами незачем. Режим только
// пассивный (EPSV, при отказе — PASV): активный не проходит NAT.
package ftp

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/textproto"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	ftpc "github.com/jlaffaye/ftp"

	"github.com/archikon/archikon/pkg/sdk"
)

// Режимы шифрования (Config.TLS).
const (
	TLSExplicit = "explicit" // AUTH TLS поверх обычного подключения (FTPES), обычно порт 21
	TLSImplicit = "implicit" // TLS с первого байта (FTPS), обычно порт 990
)

const (
	// opTimeout — срок на подключение со входом и на каждую короткую команду:
	// зависший сервер не должен подвешивать задачу.
	opTimeout = 15 * time.Second
	// statusTimeout — сколько ждать итога передачи (226) после закрытия потока
	// данных: большой файл сервер может ещё дописывать на диск.
	statusTimeout = time.Minute
	// idleTimeout — сколько поток данных может стоять без движения. Передача
	// идёт часами, но живой сервер принимает и отдаёт непрерывно.
	idleTimeout = 2 * time.Minute

	partMarker = ".part-"
)

// Config — описание назначения в R_Destinations.connection_endpoint.
// Секретов здесь нет: логин и пароль — в S_Secrets, приходят в каждый вызов.
type Config struct {
	Host string `json:"host"` // имя или адрес сервера — без схемы и порта
	// Port — порт управляющего соединения; по умолчанию 21, для неявного TLS — 990.
	Port int `json:"port,omitempty"`
	// Path — базовый каталог назначения от корня FTP-сервера: /backups/archikon.
	Path string `json:"path"`
	// TLS: пусто — обычный FTP (пароль идёт по сети открытым текстом);
	// explicit — AUTH TLS; implicit — TLS с первого байта.
	TLS string `json:"tls,omitempty"`
	// TLSInsecure — принять сертификат без проверки (самоподписанный на NAS).
	// Канал шифрован, но подлинность сервера не проверена: выбор оператора, явный.
	TLSInsecure bool `json:"tls_insecure,omitempty"`
	// QuotaBytes — сколько места отведено на сервере. Свободное место FTP не
	// сообщает; без квоты pre-flight считает место неограниченным.
	QuotaBytes int64 `json:"quota_bytes,omitempty"`
}

// Credentials — логин и пароль из S_Secrets.
type Credentials struct {
	User     string `json:"user"`
	Password string `json:"password"`
}

// Ошибки плагина.
var (
	ErrInvalidKey = errors.New("недопустимый ключ артефакта")
	ErrExists     = errors.New("ключ уже существует")
	ErrNotFound   = errors.New("ключ не найден")
	ErrNoCreds    = errors.New("не заданы логин и пароль FTP")
)

// Plugin — назначение в каталоге FTP-сервера.
type Plugin struct {
	cfg  Config
	host string // без скобок IPv6: имя для проверки сертификата
	addr string // host:port
	base string // базовый каталог: "/backups/archikon" или "/"
}

var (
	_ sdk.StoragePlugin  = (*Plugin)(nil)
	_ sdk.PartialSweeper = (*Plugin)(nil)
)

// New поднимает плагин по описанию назначения. В сеть не ходит: доступность,
// вход и каталог проверятся первым же вызовом.
func New(raw json.RawMessage) (*Plugin, error) {
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("разобрать описание назначения FTP: %w", err)
	}
	if cfg.Host == "" || cfg.Path == "" {
		return nil, errors.New("для назначения FTP нужны host и path")
	}
	if strings.Contains(cfg.Host, "://") || strings.ContainsAny(cfg.Host, "/\\ \t\r\n") {
		return nil, fmt.Errorf("host FTP %q — имя или адрес сервера, без схемы и пути", cfg.Host)
	}
	host := strings.TrimSuffix(strings.TrimPrefix(cfg.Host, "["), "]")
	if strings.Contains(host, ":") && net.ParseIP(host) == nil {
		return nil, fmt.Errorf("host FTP %q: порт задаётся отдельно, полем port", cfg.Host)
	}
	switch cfg.TLS {
	case "", TLSExplicit, TLSImplicit:
	default:
		return nil, fmt.Errorf("tls FTP %q: допустимо пусто (без шифрования), %s или %s", cfg.TLS, TLSExplicit, TLSImplicit)
	}
	if cfg.TLSInsecure && cfg.TLS == "" {
		// Оператор, скорее всего, думает, что включил шифрование, — а пароль
		// пошёл бы открытым текстом.
		return nil, errors.New("tls_insecure без tls ничего не значит: соединение не шифруется вовсе")
	}
	port := cfg.Port
	if port == 0 {
		port = 21
		if cfg.TLS == TLSImplicit {
			port = 990
		}
	}
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("порт FTP %d вне диапазона 1–65535", cfg.Port)
	}
	if cfg.QuotaBytes < 0 {
		return nil, errors.New("квота FTP не может быть отрицательной")
	}
	base, err := basePath(cfg.Path)
	if err != nil {
		return nil, err
	}
	return &Plugin{
		cfg: cfg, host: host,
		addr: net.JoinHostPort(host, strconv.Itoa(port)),
		base: base,
	}, nil
}

// basePath — базовый каталог в канонической форме. Путь абсолютный, от корня
// FTP-сервера: «от домашнего каталога» серверы понимают по-разному.
func basePath(raw string) (string, error) {
	if !strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("путь назначения FTP %q должен начинаться с / (от корня сервера)", raw)
	}
	rel := strings.Trim(raw, "/")
	if rel == "" {
		return "/", nil
	}
	if err := checkKey(rel); err != nil {
		return "", fmt.Errorf("путь назначения FTP: %w", err)
	}
	return "/" + rel, nil
}

func (p *Plugin) Manifest() sdk.StorageManifest {
	return sdk.StorageManifest{
		PluginType:        sdk.StorageFTP,
		SupportsStreaming: true, // STOR не требует знать размер заранее
		// Кто знает пароль, тот и удаляет: гарантии против удаления FTP не даёт.
		IsImmutable: false,
		// FTPS шифрует канал, а не хранимое; о шифровании на диске сервер не сообщает.
		ServerSideEncrypt: false,
		// REST+STOR позволил бы дописывать, но запись идёт во временное имя с
		// переименованием: оборванная заливка начинается заново.
		SupportsResume:    false,
		SupportsRangeRead: true, // REST + RETR
	}
}

// Put пишет артефакт. Перезапись запрещена (naming §4): существующий ключ —
// ретрай или баг, и молча затирать его нельзя.
//
// Запись идёт во временный файл рядом и переименовывается в конце: оборванная
// заливка не оставит под настоящим ключом обрубок, который выглядит как
// готовый артефакт.
//
// RNTO на большинстве серверов молча затирает существующий файл, поэтому
// отсутствие ключа проверяется дважды: до заливки и перед переименованием.
// Между последней проверкой и RNTO ключ мог появиться, но он привязан к
// point_id, и две задачи с одной точкой ядро не запускает (инв. 22) — окно
// теоретическое.
func (p *Plugin) Put(ctx context.Context, key string, r io.Reader, creds []byte) (int64, error) {
	full, err := p.remotePath(key)
	if err != nil {
		return 0, err
	}
	s, err := p.connect(ctx, creds)
	if err != nil {
		return 0, err
	}
	defer s.close()

	if _, found, err := s.size(full); err != nil {
		return 0, fmt.Errorf("проверить ключ %s: %w", key, err)
	} else if found {
		return 0, fmt.Errorf("%w: %s", ErrExists, key)
	}
	if err := s.mkdirAll(path.Dir(full)); err != nil {
		return 0, fmt.Errorf("создать каталог для %s: %w", key, err)
	}

	tmp := full + partMarker + randomSuffix()
	src := &ctxReader{ctx: ctx, r: r}
	s.arm()
	if err := s.c.Stor(tmp, src); err != nil {
		p.discard(ctx, s, tmp, creds)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, fmt.Errorf("записать %s: %w", key, ctxErr)
		}
		return 0, fmt.Errorf("записать %s: %w", key, err)
	}

	// Сервер подтвердил приём, но сверить размер дешевле, чем потом
	// разбираться с обрубком: иной сервер молча режет файл по своей квоте.
	got, found, err := s.size(tmp)
	if err != nil {
		p.discard(ctx, s, tmp, creds)
		return 0, fmt.Errorf("проверить записанное %s: %w", key, err)
	}
	if !found || got != src.n {
		p.discard(ctx, s, tmp, creds)
		return 0, fmt.Errorf("записать %s: на сервере %d байт из %d", key, got, src.n)
	}

	if _, found, err := s.size(full); err != nil {
		p.discard(ctx, s, tmp, creds)
		return 0, fmt.Errorf("проверить ключ %s: %w", key, err)
	} else if found {
		p.discard(ctx, s, tmp, creds)
		return 0, fmt.Errorf("%w: %s", ErrExists, key)
	}
	s.arm()
	if err := s.c.Rename(tmp, full); err != nil {
		p.discard(ctx, s, tmp, creds)
		return 0, fmt.Errorf("зафиксировать %s: %w", key, err)
	}
	return src.n, nil
}

// discard убирает временный файл оборванной заливки. Сессия могла умереть
// вместе с заливкой (обрыв, отмена) — тогда пробуем новой и уже без отмены:
// уборка нужна и на аварийном пути. Не вышло — файл останется, но List его
// не покажет.
func (p *Plugin) discard(ctx context.Context, s *session, tmp string, creds []byte) {
	s.arm()
	err := s.c.Delete(tmp)
	if err == nil || statusCode(err) == ftpc.StatusFileUnavailable {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*opTimeout)
	defer cancel()
	fresh, err := p.connect(ctx, creds)
	if err != nil {
		return
	}
	defer fresh.close()
	fresh.arm()
	_ = fresh.c.Delete(tmp)
}

func (p *Plugin) Fetch(ctx context.Context, key string, creds []byte) (io.ReadCloser, error) {
	return p.open(ctx, key, 0, -1, creds)
}

// FetchRange читает кусок [offset, offset+length) — REST и RETR.
func (p *Plugin) FetchRange(ctx context.Context, key string, offset, length int64, creds []byte) (io.ReadCloser, error) {
	if offset < 0 || length <= 0 {
		return nil, fmt.Errorf("%w: смещение %d длина %d", ErrInvalidKey, offset, length)
	}
	return p.open(ctx, key, offset, length, creds)
}

// open открывает чтение с offset; length < 0 — до конца файла.
func (p *Plugin) open(ctx context.Context, key string, offset, length int64, creds []byte) (io.ReadCloser, error) {
	full, err := p.remotePath(key)
	if err != nil {
		return nil, err
	}
	s, err := p.connect(ctx, creds)
	if err != nil {
		return nil, err
	}
	// Отсутствие проверяем до RETR: ядру нужно сразу отличить «артефакта нет»
	// от «оборвалось чтение».
	size, found, err := s.size(full)
	if err != nil {
		s.close()
		return nil, fmt.Errorf("открыть %s: %w", key, err)
	}
	if !found {
		s.close()
		return nil, fmt.Errorf("%w: %s", ErrNotFound, key)
	}
	if offset >= size {
		// За концом файла читать нечего, а REST за конец иной сервер не примет.
		s.close()
		return io.NopCloser(strings.NewReader("")), nil
	}
	s.arm()
	resp, err := s.c.RetrFrom(full, uint64(offset))
	if err != nil {
		s.close()
		if statusCode(err) == ftpc.StatusFileUnavailable {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, key)
		}
		return nil, fmt.Errorf("открыть %s: %w", key, err)
	}
	return &download{ctx: ctx, key: key, s: s, resp: resp, left: length}, nil
}

// List перечисляет ключи по лексикографическому префиксу — без базового
// каталога: ядро о нём не знает. Незавершённые .part-файлы наружу не
// показываем: для ядра их не существует.
//
// Обход начинается с самого глубокого каталога, который целиком входит в
// префикс, и спускается только туда, где префикс ещё может совпасть.
func (p *Plugin) List(ctx context.Context, prefix string, creds []byte) ([]string, error) {
	dir := ""
	if i := strings.LastIndex(prefix, "/"); i >= 0 {
		dir = prefix[:i]
		// Такой каталог не совпадёт ни с одним каноническим ключом — за ним
		// и в сеть не идём (и уж точно не выходим за базовый каталог).
		if checkKey(dir) != nil {
			return nil, nil
		}
	}
	s, err := p.connect(ctx, creds)
	if err != nil {
		return nil, err
	}
	defer s.close()

	var out []string
	err = p.walk(s, dir,
		func(sub string) bool {
			return strings.HasPrefix(sub+"/", prefix) || strings.HasPrefix(prefix, sub+"/")
		},
		func(key string, _ int64) {
			if strings.HasPrefix(key, prefix) && !isTemp(path.Base(key)) {
				out = append(out, key)
			}
		})
	if err != nil {
		return nil, fmt.Errorf("перечислить ключи по префиксу %q: %w", prefix, err)
	}
	sort.Strings(out)
	return out, nil
}

// SweepPartials убирает недописанные .part-файлы под префиксом — брошенные
// упавшим процессом (v1.22, sdk.PartialSweeper). Готовые ключи не трогает.
func (p *Plugin) SweepPartials(ctx context.Context, prefix string, creds []byte) (int, error) {
	dir := ""
	if i := strings.LastIndex(prefix, "/"); i >= 0 {
		dir = prefix[:i]
		if checkKey(dir) != nil {
			return 0, nil
		}
	}
	s, err := p.connect(ctx, creds)
	if err != nil {
		return 0, err
	}
	defer s.close()

	var partials []string
	err = p.walk(s, dir,
		func(sub string) bool {
			return strings.HasPrefix(sub+"/", prefix) || strings.HasPrefix(prefix, sub+"/")
		},
		func(key string, _ int64) {
			if strings.HasPrefix(key, prefix) && isTemp(path.Base(key)) {
				partials = append(partials, key)
			}
		})
	if err != nil {
		return 0, fmt.Errorf("найти недописанные под %q: %w", prefix, err)
	}
	removed := 0
	for _, key := range partials {
		s.arm()
		if err := s.c.Delete(path.Join(p.base, key)); err != nil {
			return removed, fmt.Errorf("убрать недописанный %s: %w", key, err)
		}
		removed++
	}
	return removed, nil
}

// Delete удаляет артефакт. Ядро зовёт его только на не-immutable назначениях.
func (p *Plugin) Delete(ctx context.Context, key string, creds []byte) error {
	full, err := p.remotePath(key)
	if err != nil {
		return err
	}
	s, err := p.connect(ctx, creds)
	if err != nil {
		return err
	}
	defer s.close()

	s.arm()
	if err := s.c.Delete(full); err != nil {
		if statusCode(err) != ftpc.StatusFileUnavailable {
			return fmt.Errorf("удалить %s: %w", key, err)
		}
		// 550 — это и «нет такого файла», и «нельзя». Различить можно, только
		// посмотрев: молча оставленный артефакт съел бы место незаметно.
		if _, found, serr := s.size(full); serr != nil || found {
			return fmt.Errorf("удалить %s: %w", key, err)
		}
		// Ротация идемпотентна: артефакта уже нет — цель достигнута.
		return nil
	}
	p.pruneEmptyDirs(s, key)
	return nil
}

// CheckIntegrity — shallow: файл на месте и того же размера (инв. 21:
// восстановимость этим не доказывается).
func (p *Plugin) CheckIntegrity(ctx context.Context, key string, expectedSize int64, creds []byte) (bool, error) {
	full, err := p.remotePath(key)
	if err != nil {
		return false, err
	}
	s, err := p.connect(ctx, creds)
	if err != nil {
		return false, err
	}
	defer s.close()

	size, found, err := s.size(full)
	if err != nil {
		return false, fmt.Errorf("проверить %s: %w", key, err)
	}
	return found && size == expectedSize, nil
}

// CheckQuota — место на сервере. Свободного места FTP не сообщает. Задана
// квота — свободно = квота минус занятое (сумма файлов под базовым
// каталогом); не задана — хранилище для Архикона неограниченно, и pre-flight
// по месту не откажет. Заодно это проверка доступа: адрес, вход и базовый
// каталог (его и заводим, если нет) проверяются здесь, до заливки.
func (p *Plugin) CheckQuota(ctx context.Context, creds []byte) (free, total int64, err error) {
	s, err := p.connect(ctx, creds)
	if err != nil {
		return 0, 0, err
	}
	defer s.close()

	if err := s.mkdirAll(p.base); err != nil {
		return 0, 0, fmt.Errorf("базовый каталог FTP %s: %w", p.base, err)
	}
	if p.cfg.QuotaBytes <= 0 {
		return math.MaxInt64, 0, nil
	}
	var used int64
	err = p.walk(s, "", func(string) bool { return true }, func(_ string, size int64) { used += size })
	if err != nil {
		return 0, 0, fmt.Errorf("посчитать занятое в %s: %w", p.base, err)
	}
	free = p.cfg.QuotaBytes - used
	if free < 0 {
		free = 0
	}
	return free, p.cfg.QuotaBytes, nil
}

// walk обходит дерево от каталога dir (относительно базового; "" — сам
// базовый) и отдаёт каждый файл: ключ и размер. descend решает, спускаться ли
// в подкаталог. Каталога нет — обходить нечего: пропавший посреди обхода
// подкаталог был пуст (ротация убирает только пустые).
func (p *Plugin) walk(s *session, dir string, descend func(sub string) bool, file func(key string, size int64)) error {
	stack := []string{dir}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		entries, found, err := s.list(path.Join(p.base, cur))
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		for _, e := range entries {
			// "." и ".." — сам каталог и родитель; полный путь в имени шлют
			// иные серверы для текущего каталога (MLSD type=cdir).
			if e.Name == "" || e.Name == "." || e.Name == ".." || strings.Contains(e.Name, "/") {
				continue
			}
			key := e.Name
			if cur != "" {
				key = cur + "/" + e.Name
			}
			switch e.Type {
			case ftpc.EntryTypeFolder:
				if descend(key) {
					stack = append(stack, key)
				}
			case ftpc.EntryTypeFile:
				file(key, int64(e.Size))
			}
		}
	}
	return nil
}

// pruneEmptyDirs подчищает опустевшие подкаталоги источника после ротации,
// не трогая базовый каталог. Ошибки игнорируются: непустой каталог — норма.
func (p *Plugin) pruneEmptyDirs(s *session, key string) {
	for dir := path.Dir(key); dir != "."; dir = path.Dir(dir) {
		s.arm()
		if s.c.RemoveDir(path.Join(p.base, dir)) != nil {
			return
		}
	}
}

// remotePath — путь артефакта на сервере: базовый каталог плюс ключ ядра в
// канонической форме. Ключ не нормализуем, а отвергаем: переписав его молча,
// плагин положил бы артефакт не туда, где его записал в каталоге ядро.
func (p *Plugin) remotePath(key string) (string, error) {
	if err := checkKey(key); err != nil {
		return "", err
	}
	return path.Join(p.base, key), nil
}

func checkKey(key string) error {
	if key == "" {
		return fmt.Errorf("%w: пустой", ErrInvalidKey)
	}
	// Команда FTP — строка: перевод строки в имени не передать.
	if strings.ContainsAny(key, "\x00\\\r\n") {
		return fmt.Errorf("%w: %q", ErrInvalidKey, key)
	}
	if key != path.Clean(key) || strings.HasPrefix(key, "/") || key == "." || key == ".." || strings.HasPrefix(key, "../") {
		return fmt.Errorf("%w: %q не в канонической форме", ErrInvalidKey, key)
	}
	// Такой артефакт List не покажет никогда — лучше не записать его вовсе.
	if isTemp(path.Base(key)) {
		return fmt.Errorf("%w: %q совпадает с именем временного файла", ErrInvalidKey, key)
	}
	return nil
}

// isTemp — имя временного файла незавершённой заливки: «<имя>.part-<16 hex>».
func isTemp(name string) bool {
	i := strings.LastIndex(name, partMarker)
	if i < 0 {
		return false
	}
	suffix := name[i+len(partMarker):]
	if len(suffix) != 16 {
		return false
	}
	_, err := hex.DecodeString(suffix)
	return err == nil
}

func randomSuffix() string {
	var b [8]byte
	// crypto/rand ошибок не возвращает: при сбое источника энтропии процесс
	// падает сам.
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func statusCode(err error) int {
	var te *textproto.Error
	if errors.As(err, &te) {
		return te.Code
	}
	return 0
}

// unsupported — сервер не знает команды или её параметра.
func unsupported(err error) bool {
	switch statusCode(err) {
	case ftpc.StatusBadCommand, ftpc.StatusNotImplemented, ftpc.StatusNotImplementedParameter:
		return true
	}
	return false
}

func parseCreds(raw []byte) (Credentials, error) {
	if len(raw) == 0 {
		return Credentials{}, ErrNoCreds
	}
	var c Credentials
	if err := json.Unmarshal(raw, &c); err != nil {
		// Без содержимого: пароль не должен утечь в лог.
		return Credentials{}, errors.New("не удалось разобрать логин и пароль FTP")
	}
	if c.User == "" {
		return Credentials{}, ErrNoCreds
	}
	return c, nil
}

// session — одно подключение к серверу на время вызова ядра.
type session struct {
	c *ftpc.ServerConn
	// ctrl — управляющее соединение без TLS-обёртки: сроки ставятся на него.
	ctrl net.Conn
}

// connect подключается и входит. Контекст ведёт и управляющее соединение, и
// соединения данных: функцию подключения библиотеке даём свою, иначе контекст
// действовал бы только на первое. Сроки ставятся на голые сокеты — зависший
// сервер не подвесит вызов дольше opTimeout на команду и idleTimeout на
// замерший поток данных.
func (p *Plugin) connect(ctx context.Context, raw []byte) (*session, error) {
	creds, err := parseCreds(raw)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var tlsCfg *tls.Config
	if p.cfg.TLS != "" {
		tlsCfg = &tls.Config{
			ServerName: p.host,
			// Без проверки — только по явному выбору оператора (tls_insecure).
			InsecureSkipVerify: p.cfg.TLSInsecure, //nolint:gosec // выбор оператора
			// Многие серверы пускают соединение данных, только если оно
			// продолжает TLS-сессию управляющего (vsftpd: require_ssl_reuse).
			ClientSessionCache: tls.NewLRUClientSessionCache(4),
		}
	}

	s := &session{}
	dial := func(network, addr string) (net.Conn, error) {
		d := net.Dialer{Timeout: opTimeout}
		conn, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if s.ctrl == nil {
			// Первое соединение — управляющее. Срок покрывает приветствие и
			// вход; дальше его продлевает каждая команда (arm).
			s.ctrl = conn
			_ = conn.SetDeadline(time.Now().Add(opTimeout))
			if p.cfg.TLS == TLSImplicit {
				return tls.Client(conn, tlsCfg), nil
			}
			// При явном TLS управляющее соединение после AUTH TLS обернёт
			// сама библиотека.
			return conn, nil
		}
		idle := &idleConn{Conn: conn}
		if tlsCfg != nil {
			// PROT P: данные шифруются так же, как команды.
			return tls.Client(idle, tlsCfg), nil
		}
		return idle, nil
	}

	opts := []ftpc.DialOption{
		ftpc.DialWithDialFunc(dial),
		ftpc.DialWithShutTimeout(statusTimeout),
	}
	switch p.cfg.TLS {
	case TLSExplicit:
		opts = append(opts, ftpc.DialWithExplicitTLS(tlsCfg))
	case TLSImplicit:
		opts = append(opts, ftpc.DialWithTLS(tlsCfg))
	}
	c, err := ftpc.Dial(p.addr, opts...)
	if err != nil {
		if s.ctrl != nil {
			_ = s.ctrl.Close()
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
		return nil, fmt.Errorf("подключиться к FTP-серверу %s: %w", p.addr, tlsHint(err))
	}
	s.c = c
	// Ответ сервера на вход пароля не содержит — его можно показывать.
	if err := c.Login(creds.User, creds.Password); err != nil {
		s.close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
		return nil, fmt.Errorf("войти на FTP-сервер %s: %w", p.addr, tlsHint(err))
	}
	return s, nil
}

// tlsHint добавляет к отказу проверки сертификата, что с ним делать:
// английское «x509: certificate signed by unknown authority» оператору
// ничего не говорит (v1.21). Исходная ошибка сохраняется.
func tlsHint(err error) error {
	var (
		unknown x509.UnknownAuthorityError
		host    x509.HostnameError
		invalid x509.CertificateInvalidError
	)
	switch {
	case errors.As(err, &unknown):
		return fmt.Errorf("сертификат сервера подписан неизвестным центром (самоподписанный?) — "+
			"если доверяете серверу, включите «не проверять сертификат»: %w", err)
	case errors.As(err, &host):
		return fmt.Errorf("сертификат выдан на другое имя — укажите сервер так, как в сертификате: %w", err)
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return fmt.Errorf("срок сертификата сервера истёк: %w", err)
	}
	return err
}

// arm даёт очередной команде свой срок: долгая передача данных срок
// управляющего соединения не съедает, а зависший сервер не держит вечно.
func (s *session) arm() {
	_ = s.ctrl.SetDeadline(time.Now().Add(opTimeout))
}

func (s *session) close() {
	s.arm()
	_ = s.c.Quit()
	_ = s.ctrl.Close()
}

// size — размер файла и есть ли он вообще. SIZE знают почти все серверы; кто
// не знает — ищем файл в перечне родительского каталога.
func (s *session) size(full string) (int64, bool, error) {
	s.arm()
	n, err := s.c.FileSize(full)
	switch {
	case err == nil:
		return n, true, nil
	case statusCode(err) == ftpc.StatusFileUnavailable:
		return 0, false, nil
	case !unsupported(err):
		return 0, false, err
	}
	entries, found, err := s.list(path.Dir(full))
	if err != nil || !found {
		return 0, false, err
	}
	name := path.Base(full)
	for _, e := range entries {
		if e.Name == name && e.Type == ftpc.EntryTypeFile {
			return int64(e.Size), true, nil
		}
	}
	return 0, false, nil
}

// list — содержимое одного каталога; found=false — каталога нет. На
// отсутствующий каталог серверы отвечают 550, ProFTPD на LIST — 450.
func (s *session) list(dir string) ([]*ftpc.Entry, bool, error) {
	s.arm()
	entries, err := s.c.List(dir)
	if err != nil {
		switch statusCode(err) {
		case ftpc.StatusFileUnavailable, ftpc.StatusFileActionIgnored:
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("перечислить каталог %s: %w", dir, err)
	}
	return entries, true, nil
}

// mkdirAll заводит каталог со всеми родителями. MKD существующего каталога —
// ошибка на любом сервере, поэтому сначала CWD: каталог есть — делать нечего.
func (s *session) mkdirAll(dir string) error {
	if dir == "/" || dir == "." {
		return nil
	}
	s.arm()
	if s.c.ChangeDir(dir) == nil {
		return nil
	}
	if err := s.mkdirAll(path.Dir(dir)); err != nil {
		return err
	}
	s.arm()
	if err := s.c.MakeDir(dir); err != nil {
		// Каталог мог завести параллельный вызов между CWD и MKD.
		s.arm()
		if s.c.ChangeDir(dir) == nil {
			return nil
		}
		return fmt.Errorf("создать каталог %s: %w", dir, err)
	}
	return nil
}

// download — тело артефакта вместе с его подключением: закрыть его — значит
// закрыть и поток данных, и сессию.
type download struct {
	ctx    context.Context
	key    string
	s      *session
	resp   *ftpc.Response
	left   int64 // сколько ещё отдать; < 0 — до конца файла
	done   bool  // поток дочитан и итог передачи получен
	err    error // итог: nil или причина обрыва
	closed bool
}

func (d *download) Read(b []byte) (int, error) {
	if d.done {
		if d.err != nil {
			return 0, d.err
		}
		return 0, io.EOF
	}
	if d.left == 0 {
		return 0, io.EOF
	}
	if err := d.ctx.Err(); err != nil {
		return 0, err
	}
	if d.left > 0 && int64(len(b)) > d.left {
		b = b[:d.left]
	}
	n, err := d.resp.Read(b)
	if d.left > 0 {
		d.left -= int64(n)
	}
	if errors.Is(err, io.EOF) {
		// Поток кончился. Целиком ли — знает только сервер: итог передачи
		// приходит по управляющему соединению. Без этой сверки обрыв на
		// стороне сервера выглядел бы как конец файла.
		d.done = true
		if cerr := d.resp.Close(); cerr != nil {
			d.err = fmt.Errorf("прочитать %s: сервер не подтвердил передачу: %w", d.key, cerr)
			return n, d.err
		}
		return n, io.EOF
	}
	if err != nil {
		if ctxErr := d.ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
		return n, fmt.Errorf("прочитать %s: %w", d.key, err)
	}
	return n, nil
}

func (d *download) Close() error {
	if d.closed {
		return nil
	}
	d.closed = true
	// Сначала сессия: прочитано не до конца — итог передачи («прервана») ждать
	// незачем, а с закрытым управляющим соединением resp.Close не ждёт его.
	d.s.close()
	if !d.done {
		_ = d.resp.Close()
	}
	return nil
}

// idleConn — соединение данных со сроком на каждое чтение и запись: передача
// может идти часами, но стоять без движения дольше idleTimeout — нет.
type idleConn struct{ net.Conn }

func (c *idleConn) Read(b []byte) (int, error) {
	_ = c.Conn.SetReadDeadline(time.Now().Add(idleTimeout))
	return c.Conn.Read(b)
}

func (c *idleConn) Write(b []byte) (int, error) {
	_ = c.Conn.SetWriteDeadline(time.Now().Add(idleTimeout))
	return c.Conn.Write(b)
}

// ctxReader прерывает длинную заливку по отмене контекста и считает байты:
// STOR сам не говорит, сколько ушло.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
	n   int64
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}
