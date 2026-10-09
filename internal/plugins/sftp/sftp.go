// Package sftp — плагин-назначение SFTP (OpenSSH и совместимые серверы).
//
// Основание: archikon.md §9.1–9.2, design-doc §4.2.
//
// Ключ для плагина непрозрачен (инв. 24): плагин лишь раскладывает его под
// базовым каталогом назначения и следит, чтобы ключ был в канонической форме.
//
// Ключ сервера сверяется всегда. Без заданного отпечатка плагин не
// подключается: иначе пароль и копии ушли бы тому, кто встал посередине.
package sftp

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	pkgsftp "github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/archikon/archikon/pkg/sdk"
)

const (
	defaultPort = 22
	// dialTimeout — срок на TCP-подключение и отдельно на рукопожатие SSH
	// с запуском подсистемы SFTP: сервер, принявший соединение и замолчавший,
	// не должен вешать задачу.
	dialTimeout = 15 * time.Second
	// partMarker отличает недописанный временный файл от артефакта.
	partMarker = ".part-"
	// readBuffer — сколько читать с сервера за раз. Чтение кусками больше
	// пакета SFTP (32 КБ) идёт параллельными запросами: по одному пакету на
	// круг до сервера медленный канал не прокачать.
	readBuffer = 1 << 20
)

// Config — описание назначения в R_Destinations.connection_endpoint.
// Секретов здесь нет: пароль и закрытый ключ — в S_Secrets, приходят в каждый вызов.
type Config struct {
	Host string `json:"host"`
	Port int    `json:"port,omitempty"` // по умолчанию 22
	// Path — абсолютный базовый каталог на сервере, например /backups/archikon.
	Path string `json:"path"`
	// HostKey — отпечаток ключа сервера, как его печатает ssh-keygen -l:
	// «SHA256:…». Пусто — плагин откажется подключаться и назовёт отпечаток,
	// который предъявил сервер.
	HostKey string `json:"host_key,omitempty"`
	// QuotaBytes — квота назначения, если она есть. Без квоты место берётся
	// из statvfs сервера, а не умеет он — считается неограниченным.
	QuotaBytes int64 `json:"quota_bytes,omitempty"`
}

// Credentials — учётные данные из S_Secrets. Заданы и пароль, и ключ —
// сервер выберет, каким способом пускать.
type Credentials struct {
	User       string `json:"user"`
	Password   string `json:"password,omitempty"`
	PrivateKey string `json:"private_key,omitempty"` // PEM
	Passphrase string `json:"passphrase,omitempty"`  // пароль зашифрованного закрытого ключа
}

// Ошибки плагина.
var (
	ErrInvalidKey      = errors.New("недопустимый ключ артефакта")
	ErrExists          = errors.New("ключ уже существует")
	ErrNotFound        = errors.New("ключ не найден")
	ErrNoCreds         = errors.New("не заданы учётные данные SFTP")
	ErrHostKeyUnknown  = errors.New("ключ SFTP-сервера не задан")
	ErrHostKeyMismatch = errors.New("ключ SFTP-сервера не совпадает с заданным")
)

// Plugin — назначение в каталоге SFTP-сервера.
type Plugin struct {
	cfg  Config
	addr string // host:port
	// base — базовый каталог; basePrefix — он же с косой чертой на конце,
	// для проверки «путь внутри назначения».
	base       string
	basePrefix string
	hostKey    string // отпечаток в каноническом виде «SHA256:…» или пусто
}

var (
	_ sdk.StoragePlugin  = (*Plugin)(nil)
	_ sdk.PartialSweeper = (*Plugin)(nil)
)

// New поднимает плагин по описанию назначения. В сеть не ходит: доступность,
// ключ сервера и учётные данные проверятся первым же вызовом.
func New(raw json.RawMessage) (*Plugin, error) {
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("разобрать описание назначения SFTP: %w", err)
	}
	if strings.TrimSpace(cfg.Host) == "" || cfg.Path == "" {
		return nil, errors.New("для назначения SFTP нужны host и path")
	}
	addr, err := address(cfg.Host, cfg.Port)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(cfg.Path, "/") || strings.ContainsAny(cfg.Path, "\x00\\") {
		return nil, fmt.Errorf("путь назначения SFTP %q: нужен абсолютный путь на сервере через /, например /backups/archikon", cfg.Path)
	}
	base := path.Clean(cfg.Path)
	basePrefix := base + "/"
	if base == "/" {
		basePrefix = "/"
	}
	var hostKey string
	if strings.TrimSpace(cfg.HostKey) != "" {
		if hostKey, err = canonicalFingerprint(cfg.HostKey); err != nil {
			return nil, err
		}
	}
	return &Plugin{cfg: cfg, addr: addr, base: base, basePrefix: basePrefix, hostKey: hostKey}, nil
}

func (p *Plugin) Manifest() sdk.StorageManifest {
	return sdk.StorageManifest{
		PluginType:        sdk.StorageSFTP,
		SupportsStreaming: true, // пишем потоком, размер заранее знать не нужно
		// Учётка, которой Архикон пишет, может и удалять; запрет удаления
		// правами сервера плагин не проверяет — это не WORM.
		IsImmutable:       false,
		ServerSideEncrypt: false,
		// Запись идёт во временный файл и переименовывается в конце: оборванная
		// заливка не оставит под ключом обрубок. Докачку не реализуем.
		SupportsResume:    false,
		SupportsRangeRead: true,
	}
}

// FetchHostKey — отпечаток ключа SSH-сервера (без входа): для «доверия при
// первом подключении» при создании хранилища.
//
// Рукопожатие обрывается сразу после того, как сервер предъявил ключ:
// учётные данные не нужны и никуда не уходят. Набор алгоритмов тот же, что
// у обычного подключения, — сервер предъявит тот же ключ.
func FetchHostKey(ctx context.Context, host string, port int) (string, error) {
	addr, err := address(host, port)
	if err != nil {
		return "", err
	}
	conn, err := dial(ctx, addr)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(dialTimeout))

	errEnough := errors.New("ключ сервера получен")
	var seen ssh.PublicKey
	_, _, _, err = ssh.NewClientConn(conn, addr, &ssh.ClientConfig{
		User:              "archikon",
		HostKeyAlgorithms: hostKeyAlgorithms,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			seen = key
			return errEnough
		},
	})
	if seen != nil {
		return fingerprint(seen), nil
	}
	if err == nil {
		err = errors.New("сервер не предъявил ключ")
	}
	return "", fmt.Errorf("получить ключ SFTP-сервера %s: %w", addr, ctxCause(ctx, err))
}

// Put пишет артефакт. Перезапись запрещена (naming §4): существующий ключ —
// ретрай или баг, и молча затирать его нельзя.
//
// Запись идёт во временный файл рядом и переименовывается в конце: оборванный
// put не оставит под настоящим ключом обрубок, который выглядит как готовый
// артефакт. Переименование SFTP (в отличие от posix-rename) на занятое имя
// не пишет — гонку «проверили, что ключа нет, а он появился» сервер закрывает
// сам.
func (p *Plugin) Put(ctx context.Context, key string, r io.Reader, creds []byte) (int64, error) {
	full, err := p.resolve(key)
	if err != nil {
		return 0, err
	}
	s, err := p.connect(ctx, creds)
	if err != nil {
		return 0, err
	}
	defer s.close()

	if _, err := s.sftp.Stat(full); err == nil {
		return 0, fmt.Errorf("%w: %s", ErrExists, key)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return 0, fmt.Errorf("проверить ключ %s: %w", key, ctxCause(ctx, err))
	}
	if err := s.sftp.MkdirAll(path.Dir(full)); err != nil {
		return 0, fmt.Errorf("создать каталог для %s: %w", key, ctxCause(ctx, err))
	}

	tmp := full + partMarker + randomSuffix()
	f, err := s.sftp.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return 0, fmt.Errorf("создать временный файл для %s: %w", key, ctxCause(ctx, err))
	}
	fail := func(stage string, err error) (int64, error) {
		_ = f.Close()
		p.removeTemp(ctx, s, tmp, creds)
		return 0, fmt.Errorf("%s %s: %w", stage, key, ctxCause(ctx, err))
	}

	// Параллельная запись: последовательная ждёт подтверждения каждого пакета
	// в 32 КБ, и скорость упирается в задержку канала. Дыры от записи вразнобой
	// при обрыве остаются только во временном файле, а его мы удаляем.
	written, err := f.ReadFromWithConcurrency(&ctxReader{ctx: ctx, r: r}, 0)
	if err != nil {
		return fail("записать", err)
	}
	// Данные на диск до переименования: иначе после сбоя питания сервера под
	// готовым именем окажется пустой файл. Не умеет сервер fsync — полагаемся
	// на него.
	if v, ok := s.sftp.HasExtension("fsync@openssh.com"); ok && v == "1" {
		if err := f.Sync(); err != nil {
			return fail("сбросить на диск", err)
		}
	}
	if err := f.Close(); err != nil {
		p.removeTemp(ctx, s, tmp, creds)
		return 0, fmt.Errorf("закрыть %s: %w", key, ctxCause(ctx, err))
	}
	if err := s.sftp.Rename(tmp, full); err != nil {
		p.removeTemp(ctx, s, tmp, creds)
		if _, statErr := s.sftp.Stat(full); statErr == nil {
			return 0, fmt.Errorf("%w: %s", ErrExists, key)
		}
		return 0, fmt.Errorf("зафиксировать %s: %w", key, ctxCause(ctx, err))
	}
	return written, nil
}

// removeTemp убирает недописанный временный файл. Если соединение уже
// порвала отмена контекста, убирает отдельным коротким подключением — иначе
// на сервере копились бы обрубки. Ошибки игнорируются: обрубок наружу не
// виден (List его не показывает), а настоящая ошибка уже есть.
func (p *Plugin) removeTemp(ctx context.Context, s *session, tmp string, creds []byte) {
	err := s.sftp.Remove(tmp)
	if err == nil || errors.Is(err, fs.ErrNotExist) || ctx.Err() == nil {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dialTimeout)
	defer cancel()
	s2, err := p.connect(cctx, creds)
	if err != nil {
		return
	}
	defer s2.close()
	_ = s2.sftp.Remove(tmp)
}

// Fetch открывает артефакт на чтение. Закрытие тела закрывает файл на
// сервере, сессию SFTP и SSH-соединение.
func (p *Plugin) Fetch(ctx context.Context, key string, creds []byte) (io.ReadCloser, error) {
	s, f, err := p.open(ctx, key, creds)
	if err != nil {
		return nil, err
	}
	return newRemoteReader(ctx, s, f, f, readBuffer), nil
}

// FetchRange читает кусок [offset, offset+length).
func (p *Plugin) FetchRange(ctx context.Context, key string, offset, length int64, creds []byte) (io.ReadCloser, error) {
	if offset < 0 || length <= 0 {
		return nil, fmt.Errorf("%w: смещение %d длина %d", ErrInvalidKey, offset, length)
	}
	s, f, err := p.open(ctx, key, creds)
	if err != nil {
		return nil, err
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		_ = f.Close()
		s.close()
		return nil, fmt.Errorf("перейти к смещению %d в %s: %w", offset, key, err)
	}
	return newRemoteReader(ctx, s, f, io.LimitReader(f, length), int(min(length, readBuffer))), nil
}

// open открывает файл артефакта. Отсутствие ключа — сразу ErrNotFound, а не
// на первом чтении: «артефакта нет» и «оборвалось чтение» для ядра разные вещи.
func (p *Plugin) open(ctx context.Context, key string, creds []byte) (*session, *pkgsftp.File, error) {
	full, err := p.resolve(key)
	if err != nil {
		return nil, nil, err
	}
	s, err := p.connect(ctx, creds)
	if err != nil {
		return nil, nil, err
	}
	f, err := s.sftp.Open(full)
	if err != nil {
		s.close()
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, fmt.Errorf("%w: %s", ErrNotFound, key)
		}
		return nil, nil, fmt.Errorf("открыть %s: %w", key, ctxCause(ctx, err))
	}
	return s, f, nil
}

// List перечисляет ключи по лексикографическому префиксу — относительно
// базового каталога: ядро о нём не знает. Незавершённые .part-файлы наружу не
// показываем: для ядра их не существует.
//
// Префикс — строка, а не каталог. Обход начинается с самого глубокого
// каталога, целиком вошедшего в префикс, и не спускается туда, где ключей
// с таким префиксом быть не может.
func (p *Plugin) List(ctx context.Context, prefix string, creds []byte) ([]string, error) {
	startRel := ""
	if i := strings.LastIndex(prefix, "/"); i >= 0 {
		startRel = prefix[:i]
		// Ключи канонические, значит, и каталожная часть префикса подходящего
		// ключа каноническая. Иначе под префикс не подходит ничего.
		if checkKey(startRel) != nil {
			return nil, nil
		}
	}
	s, err := p.connect(ctx, creds)
	if err != nil {
		return nil, err
	}
	defer s.close()

	start := path.Join(p.base, startRel)
	fi, err := s.sftp.Stat(start)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("перечислить ключи по префиксу %q: %w", prefix, ctxCause(ctx, err))
	}
	if !fi.IsDir() {
		return nil, nil
	}

	var out []string
	err = walk(ctx, s.sftp, start, startRel,
		func(rel string) bool {
			return strings.HasPrefix(rel+"/", prefix) || strings.HasPrefix(prefix, rel+"/")
		},
		func(rel string, _ os.FileInfo) {
			if !strings.Contains(path.Base(rel), partMarker) && strings.HasPrefix(rel, prefix) {
				out = append(out, rel)
			}
		})
	if err != nil {
		return nil, fmt.Errorf("перечислить ключи по префиксу %q: %w", prefix, ctxCause(ctx, err))
	}
	sort.Strings(out)
	return out, nil
}

// SweepPartials убирает недописанные .part-файлы под префиксом — брошенные
// упавшим процессом (v1.22, sdk.PartialSweeper). Готовые ключи не трогает.
func (p *Plugin) SweepPartials(ctx context.Context, prefix string, creds []byte) (int, error) {
	startRel := ""
	if i := strings.LastIndex(prefix, "/"); i >= 0 {
		startRel = prefix[:i]
		if checkKey(startRel) != nil {
			return 0, nil
		}
	}
	s, err := p.connect(ctx, creds)
	if err != nil {
		return 0, err
	}
	defer s.close()

	var partials []string
	err = walk(ctx, s.sftp, path.Join(p.base, startRel), startRel,
		func(rel string) bool {
			return strings.HasPrefix(rel+"/", prefix) || strings.HasPrefix(prefix, rel+"/")
		},
		func(rel string, _ os.FileInfo) {
			if strings.Contains(path.Base(rel), partMarker) && strings.HasPrefix(rel, prefix) {
				partials = append(partials, rel)
			}
		})
	if err != nil {
		return 0, fmt.Errorf("найти недописанные под %q: %w", prefix, ctxCause(ctx, err))
	}
	removed := 0
	for _, rel := range partials {
		if err := s.sftp.Remove(path.Join(p.base, rel)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return removed, fmt.Errorf("убрать недописанный %s: %w", rel, ctxCause(ctx, err))
		}
		removed++
	}
	return removed, nil
}

// Delete удаляет артефакт. Ядро зовёт его только на не-immutable назначениях.
// Ключа уже нет — цель достигнута: ротация идемпотентна.
func (p *Plugin) Delete(ctx context.Context, key string, creds []byte) error {
	full, err := p.resolve(key)
	if err != nil {
		return err
	}
	s, err := p.connect(ctx, creds)
	if err != nil {
		return err
	}
	defer s.close()
	if err := s.sftp.Remove(full); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("удалить %s: %w", key, ctxCause(ctx, err))
	}
	p.pruneEmptyDirs(s.sftp, path.Dir(full))
	return nil
}

// CheckIntegrity — shallow: файл на месте и того же размера (инв. 21:
// восстановимость этим не доказывается).
func (p *Plugin) CheckIntegrity(ctx context.Context, key string, expectedSize int64, creds []byte) (bool, error) {
	full, err := p.resolve(key)
	if err != nil {
		return false, err
	}
	s, err := p.connect(ctx, creds)
	if err != nil {
		return false, err
	}
	defer s.close()
	fi, err := s.sftp.Stat(full)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("проверить %s: %w", key, ctxCause(ctx, err))
	}
	return !fi.IsDir() && fi.Size() == expectedSize, nil
}

// CheckQuota — место на сервере. Задана квота — свободно = квота минус
// занятое (сумма файлов под базовым каталогом). Не задана — спрашиваем
// statvfs (расширение OpenSSH statvfs@openssh.com); сервер его не умеет —
// хранилище для Архикона неограниченно, и pre-flight по месту не откажет.
//
// Заодно это проверка доступа: подключение, ключ сервера, вход и базовый
// каталог (заводится, если его нет) проверяются здесь, до заливки.
func (p *Plugin) CheckQuota(ctx context.Context, creds []byte) (free, total int64, err error) {
	s, err := p.connect(ctx, creds)
	if err != nil {
		return 0, 0, err
	}
	defer s.close()
	if err := s.sftp.MkdirAll(p.base); err != nil {
		return 0, 0, fmt.Errorf("каталог назначения %s: %w", p.base, ctxCause(ctx, err))
	}

	if p.cfg.QuotaBytes > 0 {
		var used int64
		err := walk(ctx, s.sftp, p.base, "",
			func(string) bool { return true },
			func(_ string, fi os.FileInfo) { used += fi.Size() })
		if err != nil {
			return 0, 0, fmt.Errorf("посчитать занятое в %s: %w", p.base, ctxCause(ctx, err))
		}
		return max(p.cfg.QuotaBytes-used, 0), p.cfg.QuotaBytes, nil
	}

	// Доступ уже проверен выше, так что отказ statvfs значит лишь «сервер
	// не скажет», а не «назначение недоступно».
	if _, ok := s.sftp.HasExtension("statvfs@openssh.com"); ok {
		st, err := s.sftp.StatVFS(p.base)
		if err == nil && st.Blocks > 0 {
			unit := st.Frsize
			if unit == 0 {
				unit = st.Bsize
			}
			if unit > 0 {
				// Bavail, а не Bfree: место, доступное непривилегированному
				// пользователю, — ровно то, во что упрётся заливка.
				return mulClamp(st.Bavail, unit), mulClamp(st.Blocks, unit), nil
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	return math.MaxInt64, 0, nil
}

// resolve — путь на сервере: базовый каталог плюс ключ ядра в канонической
// форме. Ключ не нормализуем, а отвергаем: переписав его молча, плагин положил
// бы артефакт не туда, где его записал в каталоге ядро.
func (p *Plugin) resolve(key string) (string, error) {
	if err := checkKey(key); err != nil {
		return "", err
	}
	return path.Join(p.base, key), nil
}

func checkKey(key string) error {
	if key == "" {
		return fmt.Errorf("%w: пустой", ErrInvalidKey)
	}
	if strings.ContainsAny(key, "\x00\\") {
		return fmt.Errorf("%w: %q", ErrInvalidKey, key)
	}
	if key != path.Clean(key) || strings.HasPrefix(key, "/") || key == ".." || strings.HasPrefix(key, "../") {
		return fmt.Errorf("%w: %q не в канонической форме", ErrInvalidKey, key)
	}
	return nil
}

// pruneEmptyDirs подчищает опустевшие подкаталоги источника после ротации,
// не трогая базовый каталог. Ошибки игнорируются: непустой каталог — норма.
func (p *Plugin) pruneEmptyDirs(c *pkgsftp.Client, dir string) {
	for dir != p.base && strings.HasPrefix(dir, p.basePrefix) {
		if err := c.RemoveDirectory(dir); err != nil {
			return
		}
		dir = path.Dir(dir)
	}
}

// walk обходит дерево под dir (rel — его путь относительно базового каталога)
// и отдаёт обычные файлы; ссылки и прочее пропускает. descend решает, заходить
// ли в подкаталог. Каталог, исчезнувший посреди обхода (его подчистил
// параллельный Delete), — не ошибка.
func walk(ctx context.Context, c *pkgsftp.Client, dir, rel string, descend func(rel string) bool, visit func(rel string, fi os.FileInfo)) error {
	entries, err := c.ReadDirContext(ctx, dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("прочитать каталог %s: %w", dir, err)
	}
	for _, fi := range entries {
		childRel := path.Join(rel, fi.Name())
		switch {
		case fi.IsDir():
			if descend(childRel) {
				if err := walk(ctx, c, path.Join(dir, fi.Name()), childRel, descend, visit); err != nil {
					return err
				}
			}
		case fi.Mode().IsRegular():
			visit(childRel, fi)
		}
	}
	return nil
}

// session — одно подключение: SSH-соединение и SFTP поверх него. Пула нет:
// каждый вызов подключается заново — просто и без висящих соединений.
type session struct {
	ssh  *ssh.Client
	sftp *pkgsftp.Client
	stop func() bool // снимает обрыв соединения по отмене контекста
}

func (s *session) close() {
	s.stop()
	_ = s.sftp.Close()
	_ = s.ssh.Close()
}

// connect подключается, сверяет ключ сервера, входит и запускает SFTP.
func (p *Plugin) connect(ctx context.Context, creds []byte) (*session, error) {
	cfg, err := clientConfig(creds)
	if err != nil {
		return nil, err
	}
	var hostKeyErr error
	cfg.HostKeyCallback = func(_ string, _ net.Addr, key ssh.PublicKey) error {
		hostKeyErr = p.verifyHostKey(key)
		return hostKeyErr
	}

	conn, err := dial(ctx, p.addr)
	if err != nil {
		return nil, err
	}
	// Отмена контекста рвёт соединение: вызовы SFTP контекста не принимают,
	// и зависший сервер иначе держал бы задачу бесконечно.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(dialTimeout))
	fail := func(err error) (*session, error) {
		stop()
		_ = conn.Close()
		return nil, err
	}

	sc, chans, reqs, err := ssh.NewClientConn(conn, p.addr, cfg)
	if err != nil {
		if hostKeyErr != nil {
			return fail(hostKeyErr)
		}
		err = ctxCause(ctx, err)
		// У x/crypto/ssh отказ входа — только текстом; оператору нужен смысл,
		// а не «unable to authenticate» (v1.21).
		if strings.Contains(err.Error(), "unable to authenticate") {
			return fail(fmt.Errorf("подключиться к SFTP-серверу %s как %s: сервер не принял "+
				"пользователя, пароль или ключ: %w", p.addr, cfg.User, err))
		}
		return fail(fmt.Errorf("подключиться к SFTP-серверу %s как %s: %w", p.addr, cfg.User, err))
	}
	client := ssh.NewClient(sc, chans, reqs)
	sc2, err := pkgsftp.NewClient(client)
	if err != nil {
		_ = client.Close()
		return fail(fmt.Errorf("запустить SFTP на сервере %s: %w", p.addr, ctxCause(ctx, err)))
	}
	_ = conn.SetDeadline(time.Time{})
	return &session{ssh: client, sftp: sc2, stop: stop}, nil
}

// verifyHostKey сверяет предъявленный ключ с заданным отпечатком.
func (p *Plugin) verifyHostKey(key ssh.PublicKey) error {
	got := fingerprint(key)
	if p.hostKey == "" {
		return fmt.Errorf("%w: ключ этого сервера %s (%s) — сверьте с администратором и впишите в host_key",
			ErrHostKeyUnknown, got, key.Type())
	}
	if got != p.hostKey {
		return fmt.Errorf("%w: сервер %s предъявил %s (%s), а задан %s — возможен перехват соединения (MITM); "+
			"если ключ сменили намеренно, сверьте новый с администратором",
			ErrHostKeyMismatch, p.addr, got, key.Type(), p.hostKey)
	}
	return nil
}

// clientConfig — вход по учётным данным. Ни пароль, ни ключ в ошибки не
// попадают: сообщение уйдёт в журнал.
func clientConfig(raw []byte) (*ssh.ClientConfig, error) {
	if len(raw) == 0 {
		return nil, ErrNoCreds
	}
	var creds Credentials
	if err := json.Unmarshal(raw, &creds); err != nil {
		// Без содержимого: секрет не должен утечь в лог.
		return nil, errors.New("не удалось разобрать учётные данные SFTP")
	}
	if creds.User == "" {
		return nil, ErrNoCreds
	}
	var auth []ssh.AuthMethod
	if creds.PrivateKey != "" {
		signer, err := parsePrivateKey(creds)
		if err != nil {
			return nil, err
		}
		auth = append(auth, ssh.PublicKeys(signer))
	}
	if creds.Password != "" {
		auth = append(auth, ssh.Password(creds.Password))
	}
	if len(auth) == 0 {
		return nil, fmt.Errorf("%w: нет ни пароля, ни закрытого ключа", ErrNoCreds)
	}
	return &ssh.ClientConfig{User: creds.User, Auth: auth, HostKeyAlgorithms: hostKeyAlgorithms}, nil
}

// hostKeyAlgorithms — порядок, в котором просим у сервера ключ хоста. Свой, а
// не порядок библиотеки по умолчанию: отпечаток запоминается при создании
// хранилища, и смена порядка в новой версии x/crypto дала бы ложную тревогу
// «ключ сервера не совпал». Ed25519 — первым: такой ключ есть у любого
// современного OpenSSH.
var hostKeyAlgorithms = []string{
	ssh.KeyAlgoED25519,
	ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521,
	ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA,
}

func parsePrivateKey(creds Credentials) (ssh.Signer, error) {
	signer, err := ssh.ParsePrivateKey([]byte(creds.PrivateKey))
	var missing *ssh.PassphraseMissingError
	if errors.As(err, &missing) {
		if creds.Passphrase == "" {
			return nil, errors.New("закрытый ключ SSH зашифрован, а пароль ключа (passphrase) не задан")
		}
		signer, err = ssh.ParsePrivateKeyWithPassphrase([]byte(creds.PrivateKey), []byte(creds.Passphrase))
		if errors.Is(err, x509.IncorrectPasswordError) {
			return nil, errors.New("пароль закрытого ключа SSH не подходит")
		}
	}
	if err != nil {
		// Без текста ошибки разбора: не рискуем вынести в лог кусок ключа.
		return nil, errors.New("не удалось разобрать закрытый ключ SSH: нужен PEM (OpenSSH, PKCS#1 или PKCS#8)")
	}
	return signer, nil
}

// fingerprint — отпечаток ключа сервера, как его печатает ssh-keygen -l.
// У сертификата берём сам ключ: отпечаток не должен меняться при
// перевыпуске сертификата.
func fingerprint(key ssh.PublicKey) string {
	if cert, ok := key.(*ssh.Certificate); ok {
		key = cert.Key
	}
	return ssh.FingerprintSHA256(key)
}

// canonicalFingerprint приводит заданный оператором отпечаток к виду
// ssh.FingerprintSHA256: префикс «SHA256:», base64 без выравнивания.
func canonicalFingerprint(s string) (string, error) {
	v := strings.TrimSpace(s)
	if len(v) >= 7 && strings.EqualFold(v[:7], "SHA256:") {
		v = v[7:]
	}
	v = strings.TrimRight(v, "=")
	if sum, err := base64.RawStdEncoding.DecodeString(v); err != nil || len(sum) != 32 {
		return "", fmt.Errorf("отпечаток ключа сервера %q — не SHA256: нужен вид SHA256:…, как печатает ssh-keygen -l", s)
	}
	return "SHA256:" + v, nil
}

// address — host:port для подключения. Порт задаётся отдельным полем.
func address(host string, port int) (string, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return "", errors.New("не задан адрес SFTP-сервера")
	}
	if strings.Contains(host, "://") {
		return "", fmt.Errorf("адрес SFTP-сервера %q: нужно имя или IP, без схемы", host)
	}
	if _, _, err := net.SplitHostPort(host); err == nil {
		return "", fmt.Errorf("адрес SFTP-сервера %q: порт задаётся отдельно, полем port", host)
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	switch {
	case port == 0:
		port = defaultPort
	case port < 0 || port > 65535:
		return "", fmt.Errorf("порт SFTP %d вне диапазона 1–65535", port)
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), nil
}

func dial(ctx context.Context, addr string) (net.Conn, error) {
	d := net.Dialer{Timeout: dialTimeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("подключиться к SFTP-серверу %s: %w", addr, ctxCause(ctx, err))
	}
	return conn, nil
}

// ctxCause подменяет ошибку отменой контекста, если она и есть причина: после
// отмены соединение рвётся, и вызов падает с невнятной сетевой ошибкой.
func ctxCause(ctx context.Context, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	return err
}

// mulClamp — a*b с потолком math.MaxInt64.
func mulClamp(a, b uint64) int64 {
	if b != 0 && a > math.MaxInt64/b {
		return math.MaxInt64
	}
	return int64(a * b)
}

func randomSuffix() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Суффикс нужен лишь для уникальности временного имени; O_EXCL
		// в любом случае не даст двум писателям столкнуться молча.
		return "fallback"
	}
	return hex.EncodeToString(b[:])
}

// ctxReader прерывает длинную заливку по отмене контекста: без него put на
// терабайт игнорировал бы остановку задачи.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// remoteReader — тело артефакта на сервере. Чтение буферизовано кусками
// больше пакета SFTP — так библиотека шлёт запросы параллельно. Закрытие
// освобождает всё, что держит чтение: файл, сессию SFTP и SSH-соединение.
type remoteReader struct {
	ctx  context.Context
	r    *bufio.Reader
	file *pkgsftp.File
	s    *session

	once     sync.Once
	closeErr error
}

func newRemoteReader(ctx context.Context, s *session, f *pkgsftp.File, src io.Reader, bufSize int) *remoteReader {
	return &remoteReader{ctx: ctx, r: bufio.NewReaderSize(src, bufSize), file: f, s: s}
}

func (rr *remoteReader) Read(b []byte) (int, error) {
	n, err := rr.r.Read(b)
	return n, rr.cause(err)
}

// WriteTo отдаёт io.Copy параллельное чтение библиотеки целиком.
func (rr *remoteReader) WriteTo(w io.Writer) (int64, error) {
	n, err := rr.r.WriteTo(w)
	return n, rr.cause(err)
}

func (rr *remoteReader) cause(err error) error {
	if err == nil || errors.Is(err, io.EOF) {
		return err
	}
	return ctxCause(rr.ctx, err)
}

func (rr *remoteReader) Close() error {
	rr.once.Do(func() {
		rr.closeErr = rr.file.Close()
		rr.s.close()
	})
	return rr.closeErr
}
