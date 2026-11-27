package api

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"

	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/intent"
)

// Авторазблокировка службы (v1.49).
//
// Служба после перезапуска встаёт в LOCKED, если фразы нет в окружении. В LOCKED
// планировщик не работает вовсе — значит копии не делаются, и узнаётся об этом
// только когда кто-то откроет панель. Для сервера резервного копирования это
// недопустимо: ребут ночью — ночь без копий.
//
// Поэтому оператор может разрешить авторазблокировку: фраза запечатывается
// DPAPI (ключ машины) и лежит в каталоге состояния. Граница честная — у кого
// права администратора и доступ к диску, тот фразу достанет; поэтому это
// решение оператора, а не поведение по умолчанию, и в интерфейсе сказано прямо.

// SettingAutoUnlock — ключ настройки: включена ли авторазблокировка.
const SettingAutoUnlock = "auto_unlock"

type autoUnlockState struct {
	Enabled bool   `json:"enabled"`
	Path    string `json:"path,omitempty"`
	// Supported — платформа умеет DPAPI. На Linux/macOS фразу держит менеджер
	// служб, и притворяться, что мы это умеем, нельзя.
	Supported bool `json:"supported"`
}

// autoUnlockPath — файл с запечатанной фразой. Пустой DataDir означает, что
// сервер собран не тем путём: писать файл «относительно текущего каталога»
// службы нельзя — он окажется в system32 и никого не спасёт.
func (s *Server) autoUnlockPath() string {
	if s.DataDir == "" {
		return ""
	}
	return filepath.Join(s.DataDir, crypto.AutoUnlockFile)
}

func (s *Server) handleAutoUnlock(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	path := s.autoUnlockPath()
	_, statErr := os.Stat(path)
	enabled := statErr == nil

	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, autoUnlockState{
			Enabled: enabled, Path: path, Supported: dpapiSupported(),
		})
		return
	}

	if path == "" {
		writeError(w, http.StatusInternalServerError, "не известен каталог состояния: авторазблокировку включить нельзя")
		return
	}

	var body struct {
		Enabled    bool   `json:"enabled"`
		Passphrase string `json:"passphrase"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать запрос: "+err.Error())
		return
	}

	if !body.Enabled {
		if err := crypto.RemoveSealedPassphrase(s.DataDir); err != nil {
			writeError(w, http.StatusInternalServerError, "убрать файл авторазблокировки: "+err.Error())
			return
		}
		if err := s.saveAutoUnlockFlag(r, false); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.logf("авторазблокировка выключена: после перезапуска служба встанет в LOCKED")
		writeJSON(w, http.StatusOK, autoUnlockState{Enabled: false, Path: path, Supported: dpapiSupported()})
		return
	}

	if body.Passphrase == "" {
		// Фразу не подставляем «текущую из памяти»: оператор должен ввести её
		// сам, чтобы галочка не включалась случайно.
		writeError(w, http.StatusBadRequest, "укажите фразу шифрования: без неё нечего хранить")
		return
	}
	if !dpapiSupported() {
		writeError(w, http.StatusBadRequest, "авторазблокировка доступна только в Windows: в Linux и macOS фразу держит менеджер служб")
		return
	}
	// Проверяем фразу, а не верим на слово: иначе после ребута служба не
	// разблокируется, и оператор узнает об этом утром без копий.
	if err := s.Instance.Unlock(ctx, body.Passphrase); err != nil {
		if errors.Is(err, crypto.ErrWrongPassphrase) {
			writeError(w, http.StatusBadRequest, "фраза не подходит к этому инстансу")
			return
		}
		writeError(w, http.StatusBadRequest, "проверить фразу не удалось: "+err.Error())
		return
	}
	if err := crypto.SaveSealedPassphrase(s.DataDir, body.Passphrase); err != nil {
		writeError(w, http.StatusInternalServerError, "сохранить фразу: "+err.Error())
		return
	}
	if err := s.saveAutoUnlockFlag(r, true); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.logf("авторазблокировка включена: после перезапуска служба поднимется без оператора")
	writeJSON(w, http.StatusOK, autoUnlockState{Enabled: true, Path: path, Supported: true})
}

func (s *Server) saveAutoUnlockFlag(r *http.Request, enabled bool) error {
	ctx := r.Context()
	if err := s.recordIntent(r, intent.EntityInstanceSetting, SettingAutoUnlock, intent.ActionUpdate,
		map[string]any{"enabled": enabled}); err != nil {
		return err
	}
	value := "false"
	if enabled {
		value = "true"
	}
	_, err := s.DB.ExecContext(ctx,
		`INSERT INTO R_InstanceSettings (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`,
		SettingAutoUnlock, value)
	return err
}
