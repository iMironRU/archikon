// Package webui — встроенный в бинарник локальный PWA (§13).
//
// Статика вкомпилирована через embed: единый бинарник остаётся единым, отдельно
// раздавать файлы не нужно. Данные PWA берёт из того же API (инв. 25) — здесь
// только оболочка.
package webui

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"
)

//go:embed static
var files embed.FS

// Handler отдаёт оболочку PWA.
//
// SPA-фолбэк: неизвестный путь без расширения — это маршрут внутри приложения,
// отдаём index.html, роутер разберётся сам. Путь с расширением, которого нет,
// честно возвращает 404, а не подсовывает HTML вместо картинки.
func Handler() http.Handler {
	sub, err := fs.Sub(files, "static")
	if err != nil {
		panic("webui: не найдена встроенная статика: " + err.Error())
	}
	fileServer := http.FileServer(http.FS(sub))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clean := strings.TrimPrefix(r.URL.Path, "/")
		if clean == "" {
			clean = "index.html"
		}

		if _, err := fs.Stat(sub, clean); err != nil {
			if strings.Contains(clean[strings.LastIndex(clean, "/")+1:], ".") {
				http.NotFound(w, r) // запрошен конкретный файл, а его нет
				return
			}
			r.URL.Path = "/" // маршрут приложения → оболочка
		}
		fileServer.ServeHTTP(w, r)
	})
}
