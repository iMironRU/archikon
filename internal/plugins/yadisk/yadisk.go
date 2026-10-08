// Package yadisk — плагин-назначение «Яндекс Диск» поверх REST API Диска
// (https://cloud-api.yandex.net/v1/disk).
//
// Основание: archikon.md §9.1–9.2, design-doc §4.2.
//
// Ключ для плагина непрозрачен (инв. 24): плагин лишь приписывает его к
// базовой папке назначения и следит, чтобы ключ был в канонической форме.
// OAuth-токен приходит в каждый вызов из S_Secrets и не попадает ни в
// ошибки, ни в лог.
package yadisk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/archikon/archikon/pkg/sdk"
)

const (
	defaultPath   = "disk:/Archikon"
	defaultAPIURL = "https://cloud-api.yandex.net"

	diskEndpoint     = "/v1/disk"
	resourceEndpoint = "/v1/disk/resources"
	uploadEndpoint   = "/v1/disk/resources/upload"
	downloadEndpoint = "/v1/disk/resources/download"

	// pageSize — сколько вложенных ресурсов просить за один запрос листинга.
	// По умолчанию API отдаёт 20 — для каталога точек это сотни запросов.
	pageSize = 1000
	// listFields — только то, что нужно обходу: без превью, хешей и дат
	// ответ на тысячу элементов в разы меньше.
	listFields = "type,_embedded.items.name,_embedded.items.type,_embedded.items.size,_embedded.total"
	// maxJSON — потолок ответа API. Защита от бесконечного тела, а не лимит
	// листинга: страница в тысячу элементов с listFields — десятки килобайт.
	maxJSON = 16 << 20
)

// Config — описание назначения в R_Destinations.connection_endpoint.
// Секретов здесь нет: OAuth-токен — в S_Secrets, приходит в каждый вызов.
type Config struct {
	// Path — базовая папка назначения: disk:/… (весь Диск) или app:/… (папка
	// приложения). По умолчанию disk:/Archikon.
	Path string `json:"path,omitempty"`
	// APIURL — адрес REST API; по умолчанию https://cloud-api.yandex.net.
	// Подменяется в тестах.
	APIURL string `json:"api_url,omitempty"`
	// QuotaBytes — собственный лимит Архикона на Диске. Без него pre-flight
	// смотрит на свободное место всего Диска.
	QuotaBytes int64 `json:"quota_bytes,omitempty"`
}

// Credentials — OAuth-токен из S_Secrets.
type Credentials struct {
	Token string `json:"token"`
}

// Ошибки плагина.
var (
	ErrInvalidKey = errors.New("недопустимый ключ артефакта")
	ErrExists     = errors.New("ключ уже существует")
	ErrNotFound   = errors.New("ключ не найден")
	ErrNoCreds    = errors.New("не задан OAuth-токен Яндекс Диска")
)

// Plugin — назначение в папке Яндекс Диска.
type Plugin struct {
	cfg     Config
	api     *url.URL
	scheme  string // "disk:" или "app:"
	baseRel string // базовая папка без схемы и слешей по краям; пусто — корень
	// meta — короткие запросы к API: таймаут на весь запрос.
	meta *http.Client
	// data — тела заливки и скачивания. Общего таймаута нет: копия на
	// сотни гигабайт идёт часами; держат её контекст задачи и таймауты
	// транспорта на соединение и заголовки ответа.
	data *http.Client
}

var _ sdk.StoragePlugin = (*Plugin)(nil)

// New поднимает плагин по описанию назначения. В сеть не ходит: доступность
// и токен проверятся первым же вызовом.
func New(raw json.RawMessage) (*Plugin, error) {
	var cfg Config
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, fmt.Errorf("разобрать описание назначения Яндекс Диска: %w", err)
		}
	}
	if cfg.Path == "" {
		cfg.Path = defaultPath
	}
	scheme, baseRel, err := parseBase(cfg.Path)
	if err != nil {
		return nil, err
	}
	if cfg.APIURL == "" {
		cfg.APIURL = defaultAPIURL
	}
	api, err := url.Parse(strings.TrimSuffix(cfg.APIURL, "/"))
	if err != nil || api.Host == "" {
		return nil, fmt.Errorf("адрес API Яндекс Диска %q — не адрес вида https://host", cfg.APIURL)
	}
	if api.Scheme != "https" && api.Scheme != "http" {
		return nil, fmt.Errorf("адрес API Яндекс Диска %q: схема должна быть https или http", cfg.APIURL)
	}
	if cfg.QuotaBytes < 0 {
		return nil, errors.New("квота назначения Яндекс Диска не может быть отрицательной")
	}

	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 15 * time.Second,
		// Отсчёт — после того, как тело запроса ушло целиком: заливщику
		// нужно время дописать большой файл, но молчать вечно он не должен.
		ResponseHeaderTimeout: 10 * time.Minute,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          10,
	}
	return &Plugin{
		cfg: cfg, api: api, scheme: scheme, baseRel: baseRel,
		meta: &http.Client{Transport: tr, Timeout: 30 * time.Second},
		data: &http.Client{Transport: tr},
	}, nil
}

// parseBase разбирает базовую папку: схема disk:/ или app:/ и путь за ней.
// Путь, как и ключ, не нормализуем, а отвергаем — кроме слешей по краям.
func parseBase(p string) (scheme, rel string, err error) {
	for _, s := range []string{"disk:", "app:"} {
		if strings.HasPrefix(p, s+"/") {
			scheme = s
			break
		}
	}
	if scheme == "" {
		return "", "", fmt.Errorf("папка Яндекс Диска %q должна начинаться с disk:/ или app:/", p)
	}
	rel = strings.Trim(strings.TrimPrefix(p, scheme), "/")
	if rel != "" {
		if err := checkKey(rel); err != nil {
			return "", "", fmt.Errorf("папка Яндекс Диска: %w", err)
		}
	}
	return scheme, rel, nil
}

func (p *Plugin) Manifest() sdk.StorageManifest {
	return sdk.StorageManifest{
		PluginType: sdk.StorageYandexDisk,
		// Поток неизвестной длины уходит chunked (Transfer-Encoding: chunked).
		// Для WebDAV Диска chunked задокументирован; для ссылки заливки REST
		// API — нет, на живом Диске это ещё не проверено.
		SupportsStreaming: true,
		// Токен с правом записи удаляет файлы — это не WORM.
		IsImmutable:       false,
		ServerSideEncrypt: false,
		// Файл появляется на Диске целиком, когда заливка завершена: обрубка
		// под ключом не будет. Докачку не реализуем.
		SupportsResume: false,
		// Range ссылкой скачивания не обещан: если он проигнорирован, начало
		// файла вычитывается и выбрасывается (см. FetchRange).
		SupportsRangeRead: true,
	}
}

// Put пишет артефакт. Перезапись запрещена (naming §4): существующий ключ —
// ретрай или баг, и молча затирать его нельзя.
//
// Проверка «ключа нет» и заливка — несколько запросов: между ними ключ мог
// появиться. Ключ привязан к point_id, и две задачи с одной точкой ядро не
// запускает (инв. 22); к тому же ссылку на заливку просим с overwrite=false,
// и Диск сам откажет, если файл уже есть.
func (p *Plugin) Put(ctx context.Context, key string, r io.Reader, creds []byte) (int64, error) {
	full, err := p.objectPath(key)
	if err != nil {
		return 0, err
	}
	token, err := parseToken(creds)
	if err != nil {
		return 0, err
	}
	if _, found, err := p.stat(ctx, token, full); err != nil {
		return 0, fmt.Errorf("проверить ключ %s: %w", key, err)
	} else if found {
		return 0, fmt.Errorf("%w: %s", ErrExists, key)
	}
	if err := p.mkdirs(ctx, token, key); err != nil {
		return 0, fmt.Errorf("создать папки для %s: %w", key, err)
	}

	var up link
	err = p.call(ctx, token, http.MethodGet, uploadEndpoint, url.Values{"path": {full}, "overwrite": {"false"}}, &up)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.Status == http.StatusConflict && ae.Code != "DiskPathDoesntExistsError" {
			return 0, fmt.Errorf("%w: %s", ErrExists, key)
		}
		return 0, fmt.Errorf("получить адрес заливки %s: %w", key, err)
	}
	method, href, err := p.target(up, http.MethodPut)
	if err != nil {
		return 0, fmt.Errorf("получить адрес заливки %s: %w", key, err)
	}

	size, err := bodySize(r)
	if err != nil {
		return 0, fmt.Errorf("записать %s: %w", key, err)
	}
	body := &countingReader{r: r}
	req, err := http.NewRequestWithContext(ctx, method, href, body)
	if err != nil {
		return 0, fmt.Errorf("записать %s: %w", key, err)
	}
	switch {
	case size == 0:
		// Пустое тело с ContentLength 0 Go счёл бы потоком неизвестной длины.
		req.Body, req.ContentLength = http.NoBody, 0
	case size > 0:
		req.ContentLength = size
	default:
		req.ContentLength = -1 // chunked
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	// Токен на адрес заливки не нужен (так в документации API) — и не уходит.
	resp, err := p.data.Do(req)
	if err != nil {
		return 0, fmt.Errorf("записать %s: %w", key, bareErr(err))
	}
	defer drainClose(resp.Body)
	switch resp.StatusCode {
	case http.StatusCreated, http.StatusAccepted:
		// 202 — файл принят, но в Диск ещё переносится: он может появиться
		// в листинге и в shallow-проверке с задержкой.
		return body.n, nil
	default:
		return 0, fmt.Errorf("записать %s: %w", key, readAPIError(resp))
	}
}

func (p *Plugin) Fetch(ctx context.Context, key string, creds []byte) (io.ReadCloser, error) {
	resp, err := p.download(ctx, key, creds, "")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer drainClose(resp.Body)
		return nil, fmt.Errorf("скачать %s: %w", key, readAPIError(resp))
	}
	return resp.Body, nil
}

// FetchRange читает кусок [offset, offset+length). Ссылка скачивания Range
// понимать не обязана: на ответ целиком (200) начало файла вычитывается и
// выбрасывается — верно, но для дальнего смещения дорого.
func (p *Plugin) FetchRange(ctx context.Context, key string, offset, length int64, creds []byte) (io.ReadCloser, error) {
	if offset < 0 || length <= 0 {
		return nil, fmt.Errorf("%w: смещение %d длина %d", ErrInvalidKey, offset, length)
	}
	resp, err := p.download(ctx, key, creds, fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusPartialContent:
		if start, ok := rangeStart(resp.Header.Get("Content-Range")); ok && start != offset {
			drainClose(resp.Body)
			return nil, fmt.Errorf("скачать %s: Диск отдал кусок с %d вместо %d", key, start, offset)
		}
	case http.StatusOK:
		if _, err := io.CopyN(io.Discard, resp.Body, offset); err != nil {
			drainClose(resp.Body)
			if errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("скачать %s: смещение %d за концом файла", key, offset)
			}
			return nil, fmt.Errorf("скачать %s: дойти до смещения %d: %w", key, offset, err)
		}
	case http.StatusRequestedRangeNotSatisfiable:
		drainClose(resp.Body)
		return nil, fmt.Errorf("скачать %s: смещение %d за концом файла", key, offset)
	default:
		defer drainClose(resp.Body)
		return nil, fmt.Errorf("скачать %s: %w", key, readAPIError(resp))
	}
	return &sectionReadCloser{Reader: io.LimitReader(resp.Body, length), closer: resp.Body}, nil
}

// download получает у API ссылку на скачивание и открывает её. rng — значение
// заголовка Range или пусто. Ответ разбирает и закрывает вызывающий.
func (p *Plugin) download(ctx context.Context, key string, creds []byte, rng string) (*http.Response, error) {
	full, err := p.objectPath(key)
	if err != nil {
		return nil, err
	}
	token, err := parseToken(creds)
	if err != nil {
		return nil, err
	}
	var dl link
	if err := p.call(ctx, token, http.MethodGet, downloadEndpoint, url.Values{"path": {full}}, &dl); err != nil {
		if statusOf(err) == http.StatusNotFound {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, key)
		}
		return nil, fmt.Errorf("получить ссылку на %s: %w", key, err)
	}
	method, href, err := p.target(dl, http.MethodGet)
	if err != nil {
		return nil, fmt.Errorf("получить ссылку на %s: %w", key, err)
	}
	req, err := http.NewRequestWithContext(ctx, method, href, nil)
	if err != nil {
		return nil, fmt.Errorf("скачать %s: %w", key, err)
	}
	// По документации скачивать нужно с тем же токеном. Отдаём его только
	// хостам Яндекса; на редиректе в чужой домен (*.storage.yandex.net)
	// http.Client сам снимает Authorization — там ссылка уже подписана.
	if p.tokenAllowed(req.URL) {
		req.Header.Set("Authorization", "OAuth "+token)
	}
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	resp, err := p.data.Do(req)
	if err != nil {
		return nil, fmt.Errorf("скачать %s: %w", key, bareErr(err))
	}
	return resp, nil
}

// List перечисляет ключи по лексикографическому префиксу — без базовой папки
// назначения: ядро о ней не знает.
//
// Диск хранит папки, а не плоские ключи, поэтому обход начинается с самой
// глубокой папки, целиком лежащей в префиксе, и спускается только туда, где
// подходящие ключи могут быть.
func (p *Plugin) List(ctx context.Context, prefix string, creds []byte) ([]string, error) {
	token, err := parseToken(creds)
	if err != nil {
		return nil, err
	}
	start := ""
	if i := strings.LastIndex(prefix, "/"); i > 0 {
		start = prefix[:i]
		// Папку из префикса тоже не нормализуем: «a/../» увёл бы обход за
		// пределы назначения, а канонических ключей под ним всё равно нет.
		if err := checkKey(start); err != nil {
			return nil, fmt.Errorf("перечислить ключи по префиксу %q: %w", prefix, err)
		}
	}
	var out []string
	err = p.walk(ctx, token, start, prefix, func(key string, _ int64) {
		out = append(out, key)
	})
	if err != nil {
		return nil, fmt.Errorf("перечислить ключи по префиксу %q: %w", prefix, err)
	}
	// Постраничный листинг идёт по смещению: файл, появившийся посреди
	// обхода, может сдвинуть страницу и прийти дважды.
	slices.Sort(out)
	return slices.Compact(out), nil
}

// Delete удаляет артефакт мимо Корзины. Ядро зовёт его только на
// не-immutable назначениях. Ключа уже нет — цель достигнута.
func (p *Plugin) Delete(ctx context.Context, key string, creds []byte) error {
	full, err := p.objectPath(key)
	if err != nil {
		return err
	}
	token, err := parseToken(creds)
	if err != nil {
		return err
	}
	// 204 — удалено, 202 — удаление начато асинхронно (так Диск отвечает
	// на непустую папку): для ротации оба означают «сделано».
	err = p.call(ctx, token, http.MethodDelete, resourceEndpoint, url.Values{"path": {full}, "permanently": {"true"}}, nil)
	if err != nil && statusOf(err) != http.StatusNotFound {
		return fmt.Errorf("удалить %s: %w", key, err)
	}
	return nil
}

// CheckIntegrity — shallow: файл на месте и того же размера (инв. 21:
// восстановимость этим не доказывается).
func (p *Plugin) CheckIntegrity(ctx context.Context, key string, expectedSize int64, creds []byte) (bool, error) {
	full, err := p.objectPath(key)
	if err != nil {
		return false, err
	}
	token, err := parseToken(creds)
	if err != nil {
		return false, err
	}
	res, found, err := p.stat(ctx, token, full)
	if err != nil {
		return false, fmt.Errorf("проверить %s: %w", key, err)
	}
	if !found {
		return false, nil
	}
	return res.Type == "file" && res.Size == expectedSize, nil
}

// CheckQuota — место на Диске. Это и проверка доступа: токен проверяется
// здесь, до заливки.
//
// Без квоты назначения — свободное место всего Диска. С квотой — квота минус
// занятое файлами базовой папки, но не больше, чем свободно на Диске: своя
// квота не создаёт места, которого нет.
func (p *Plugin) CheckQuota(ctx context.Context, creds []byte) (free, total int64, err error) {
	token, err := parseToken(creds)
	if err != nil {
		return 0, 0, err
	}
	var d struct {
		TotalSpace int64 `json:"total_space"`
		UsedSpace  int64 `json:"used_space"`
	}
	if err := p.call(ctx, token, http.MethodGet, diskEndpoint, nil, &d); err != nil {
		return 0, 0, fmt.Errorf("узнать место на Яндекс Диске: %w", err)
	}
	diskFree := max(d.TotalSpace-d.UsedSpace, 0)
	if p.cfg.QuotaBytes <= 0 {
		return diskFree, d.TotalSpace, nil
	}
	var used int64
	if err := p.walk(ctx, token, "", "", func(_ string, size int64) { used += size }); err != nil {
		return 0, 0, fmt.Errorf("посчитать занятое в %s: %w", p.diskPath(""), err)
	}
	free = min(max(p.cfg.QuotaBytes-used, 0), diskFree)
	return free, p.cfg.QuotaBytes, nil
}

// objectPath — путь файла на Диске: базовая папка плюс ключ ядра в
// канонической форме. Ключ не нормализуем, а отвергаем: переписав его молча,
// плагин положил бы артефакт не туда, где его записал в каталоге ядро.
func (p *Plugin) objectPath(key string) (string, error) {
	if err := checkKey(key); err != nil {
		return "", err
	}
	return p.diskPath(key), nil
}

// diskPath — путь на Диске для пути rel относительно базовой папки.
func (p *Plugin) diskPath(rel string) string {
	return p.scheme + "/" + path.Join(p.baseRel, rel)
}

// mkdirs заводит папки от корня Диска до родителя ключа, сверху вниз: API
// создаёт папку, только если родитель уже есть. 409 — папка уже есть.
func (p *Plugin) mkdirs(ctx context.Context, token, key string) error {
	dir := path.Dir(path.Join(p.baseRel, key))
	if dir == "." {
		return nil
	}
	acc := ""
	for part := range strings.SplitSeq(dir, "/") {
		acc = path.Join(acc, part)
		err := p.call(ctx, token, http.MethodPut, resourceEndpoint, url.Values{"path": {p.scheme + "/" + acc}}, nil)
		if err != nil && statusOf(err) != http.StatusConflict {
			return fmt.Errorf("папка %s: %w", p.scheme+"/"+acc, err)
		}
	}
	return nil
}

// stat — метаданные ресурса; found=false, если его нет.
func (p *Plugin) stat(ctx context.Context, token, full string) (res resource, found bool, err error) {
	err = p.call(ctx, token, http.MethodGet, resourceEndpoint, url.Values{"path": {full}, "fields": {"type,size"}}, &res)
	if statusOf(err) == http.StatusNotFound {
		return resource{}, false, nil
	}
	if err != nil {
		return resource{}, false, err
	}
	return res, true, nil
}

// walk обходит папку rel (относительно базовой) и всё, что глубже, отдавая fn
// файлы, чей ключ начинается с prefix. В подпапки, где таких ключей быть не
// может, не спускается. Папки нет — ключей в ней тоже нет.
func (p *Plugin) walk(ctx context.Context, token, rel, prefix string, fn func(key string, size int64)) error {
	dir := p.diskPath(rel)
	for offset := 0; ; {
		var res resource
		q := url.Values{
			"path":   {dir},
			"limit":  {strconv.Itoa(pageSize)},
			"offset": {strconv.Itoa(offset)},
			"sort":   {"name"},
			"fields": {listFields},
		}
		err := p.call(ctx, token, http.MethodGet, resourceEndpoint, q, &res)
		if statusOf(err) == http.StatusNotFound {
			return nil
		}
		if err != nil {
			return fmt.Errorf("папка %s: %w", dir, err)
		}
		if res.Embedded == nil {
			return nil // не папка, а файл: вложенных ключей нет
		}
		for _, it := range res.Embedded.Items {
			key := path.Join(rel, it.Name)
			switch it.Type {
			case "dir":
				if strings.HasPrefix(key+"/", prefix) || strings.HasPrefix(prefix, key+"/") {
					if err := p.walk(ctx, token, key, prefix, fn); err != nil {
						return err
					}
				}
			case "file":
				if strings.HasPrefix(key, prefix) {
					fn(key, it.Size)
				}
			}
		}
		offset += len(res.Embedded.Items)
		if len(res.Embedded.Items) == 0 || offset >= res.Embedded.Total {
			return nil
		}
	}
}

// call — запрос к REST API Диска. 2xx — успех, тело (если out не nil)
// разбирается в out; иначе — *apiError.
func (p *Plugin) call(ctx context.Context, token, method, endpoint string, q url.Values, out any) error {
	u := *p.api
	u.Path += endpoint
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "OAuth "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Language", "ru")
	resp, err := p.meta.Do(req)
	if err != nil {
		return bareErr(err)
	}
	defer drainClose(resp.Body)
	if resp.StatusCode/100 != 2 {
		return readAPIError(resp)
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSON)).Decode(out); err != nil {
		return fmt.Errorf("разобрать ответ API Яндекс Диска: %w", err)
	}
	return nil
}

// target проверяет ссылку из ответа API (заливка, скачивание) и даёт метод
// и адрес. Сам адрес в ошибку не попадает: он подписан и работает без токена.
func (p *Plugin) target(l link, defaultMethod string) (method, href string, err error) {
	if l.Templated {
		return "", "", errors.New("API Яндекс Диска вернул ссылку-шаблон — такие плагин не поддерживает")
	}
	u, err := url.Parse(l.Href)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != p.api.Scheme) {
		return "", "", errors.New("API Яндекс Диска вернул негодную ссылку")
	}
	method = l.Method
	if method == "" {
		method = defaultMethod
	}
	return method, l.Href, nil
}

// tokenAllowed — можно ли отдать токен по ссылке из ответа API: только самому
// API и хостам Яндекса по https.
func (p *Plugin) tokenAllowed(u *url.URL) bool {
	if u.Scheme == p.api.Scheme && u.Host == p.api.Host {
		return true
	}
	if u.Scheme != "https" {
		return false
	}
	host := u.Hostname()
	for _, domain := range []string{".yandex.ru", ".yandex.net", ".yandex.com"} {
		if strings.HasSuffix(host, domain) {
			return true
		}
	}
	return false
}

// resource — ресурс Диска (файл или папка) в объёме, нужном плагину.
type resource struct {
	Name     string `json:"name"`
	Type     string `json:"type"` // "dir" | "file"
	Size     int64  `json:"size"`
	Embedded *struct {
		Items []resource `json:"items"`
		Total int        `json:"total"`
	} `json:"_embedded"`
}

// link — ответ API со ссылкой (заливка, скачивание).
type link struct {
	Href      string `json:"href"`
	Method    string `json:"method"`
	Templated bool   `json:"templated"`
}

// apiError — отказ Диска. Описание берётся из ответа API: токена в нём нет
// (API его не возвращает), адреса запроса — тоже.
type apiError struct {
	Status      int
	Code        string // поле error ответа: DiskNotFoundError и т.п.
	Description string
}

func (e *apiError) Error() string {
	var msg string
	switch e.Status {
	case http.StatusUnauthorized:
		return "токен Яндекс Диска не подходит или истёк"
	case http.StatusForbidden:
		msg = "нет доступа к Яндекс Диску"
	case http.StatusInsufficientStorage:
		return "на Яндекс Диске нет места"
	case http.StatusRequestEntityTooLarge:
		msg = "файл больше, чем разрешает Яндекс Диск"
	case http.StatusLocked:
		msg = "Яндекс Диск на техработах или ресурс заблокирован"
	case http.StatusTooManyRequests:
		msg = "Яндекс Диск ограничил частоту запросов"
	default:
		msg = fmt.Sprintf("Яндекс Диск ответил %d", e.Status)
	}
	if e.Description != "" {
		msg += ": " + e.Description
	}
	return msg
}

// readAPIError собирает *apiError из ответа не-2xx. Тело — JSON
// {message, description, error}; не JSON (заливщик, прокси) — только статус.
func readAPIError(resp *http.Response) error {
	e := &apiError{Status: resp.StatusCode}
	var body struct {
		Message     string `json:"message"`
		Description string `json:"description"`
		Error       string `json:"error"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body) == nil {
		e.Code = body.Error
		e.Description = body.Description
		if e.Description == "" {
			e.Description = body.Message
		}
		if e.Description == "" {
			e.Description = body.Error
		}
	}
	if e.Description == "" {
		e.Description = http.StatusText(resp.StatusCode)
	}
	return e
}

func statusOf(err error) int {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Status
	}
	return 0
}

// bareErr снимает с сетевой ошибки обёртку *url.Error: в ней полный адрес
// запроса, а ссылки на заливку и скачивание подписаны и работают без токена —
// в лог им незачем. Причина (таймаут, отмена контекста) сохраняется.
func bareErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func parseToken(raw []byte) (string, error) {
	if len(raw) == 0 {
		return "", ErrNoCreds
	}
	var creds Credentials
	if err := json.Unmarshal(raw, &creds); err != nil {
		// Без содержимого: токен не должен утечь в лог.
		return "", errors.New("не удалось разобрать OAuth-токен Яндекс Диска")
	}
	token := strings.TrimSpace(creds.Token)
	if token == "" {
		return "", ErrNoCreds
	}
	return token, nil
}

// bodySize — длина потока, если её можно узнать, ничего из него не прочитав;
// -1 — неизвестна, тогда заливка идёт chunked. С известной длиной транспорт
// сам заметит поток, оборвавшийся раньше обещанного.
func bodySize(r io.Reader) (int64, error) {
	if l, ok := r.(interface{ Len() int }); ok {
		return int64(l.Len()), nil
	}
	s, ok := r.(io.Seeker)
	if !ok {
		return -1, nil
	}
	if st, ok := r.(interface{ Stat() (os.FileInfo, error) }); ok {
		// Файл: у канала или устройства размер в Stat ничего не значит.
		fi, err := st.Stat()
		if err != nil || !fi.Mode().IsRegular() {
			return -1, nil
		}
	}
	cur, err := s.Seek(0, io.SeekCurrent)
	if err != nil {
		return -1, nil
	}
	end, err := s.Seek(0, io.SeekEnd)
	if err != nil {
		return -1, nil
	}
	if _, err := s.Seek(cur, io.SeekStart); err != nil {
		return 0, fmt.Errorf("вернуть позицию потока после замера длины: %w", err)
	}
	if end < cur {
		return -1, nil
	}
	return end - cur, nil
}

// rangeStart — начало куска из Content-Range вида «bytes 10-19/100».
func rangeStart(v string) (int64, bool) {
	rest, ok := strings.CutPrefix(v, "bytes ")
	if !ok {
		return 0, false
	}
	first, _, ok := strings.Cut(rest, "-")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(first), 10, 64)
	return n, err == nil
}

func drainClose(body io.ReadCloser) {
	// Дочитать немного — чтобы соединение вернулось в пул; большое тело
	// дешевле бросить вместе с соединением.
	_, _ = io.CopyN(io.Discard, body, 64<<10)
	_ = body.Close()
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

// countingReader считает отданные байты: Put возвращает, сколько ушло.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.n += int64(n)
	return n, err
}

type sectionReadCloser struct {
	io.Reader
	closer io.Closer
}

func (s *sectionReadCloser) Close() error { return s.closer.Close() }
