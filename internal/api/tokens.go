package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Токены доступа (v1.11). Два источника:
//   - переменные окружения (ARCHIKON_TOKEN_OPERATOR/_VIEWER) — первый вход и
//     аварийный ключ; из интерфейса не отзываются;
//   - S_ApiTokens — выпущенные оператором; хранится только SHA-256, сам
//     токен показывается один раз.
//
// Учётные данные: в журнал намерений и git-экспорт не пишутся.

// tokenIdentity — кто пришёл: id токена (для «это ваш токен» и отзыва) и роль.
type tokenIdentity struct {
	ID   string
	Role string
}

const envTokenPrefix = "env-"

// touchEvery — как часто обновлять last_used_at: отметка нужна оператору
// («этим токеном давно не пользовались»), а не аудит каждого запроса, и
// писать в базу на каждый GET незачем.
const touchEvery = 5 * time.Minute

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// resolveToken — роль по токену: сначала окружение, потом выпущенные.
func (s *Server) resolveToken(ctx context.Context, token string) (tokenIdentity, bool, error) {
	if role, ok := s.Tokens[token]; ok {
		return tokenIdentity{ID: envTokenPrefix + role, Role: role}, true, nil
	}
	var id tokenIdentity
	err := s.DB.QueryRowContext(ctx,
		`SELECT id, role FROM S_ApiTokens WHERE token_hash = ? AND revoked_at IS NULL`,
		hashToken(token)).Scan(&id.ID, &id.Role)
	if errors.Is(err, sql.ErrNoRows) {
		return tokenIdentity{}, false, nil
	}
	if err != nil {
		return tokenIdentity{}, false, fmt.Errorf("проверить токен: %w", err)
	}
	s.touchToken(ctx, id.ID)
	return id, true, nil
}

func (s *Server) touchToken(ctx context.Context, id string) {
	s.tokenMu.Lock()
	if s.touched == nil {
		s.touched = map[string]time.Time{}
	}
	if last, ok := s.touched[id]; ok && time.Since(last) < touchEvery {
		s.tokenMu.Unlock()
		return
	}
	s.touched[id] = time.Now()
	s.tokenMu.Unlock()
	// Отметка не важнее запроса: не записалась — не повод отказывать.
	_, _ = s.DB.ExecContext(ctx, `UPDATE S_ApiTokens SET last_used_at = CURRENT_TIMESTAMP WHERE id = ?`, id)
}

type tokenView struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Role       string     `json:"role"`
	Source     string     `json:"source"` // db | env
	CreatedAt  *time.Time `json:"created_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
	// Current — токен этого запроса: отзывать его — выйти самому.
	Current bool `json:"current"`
}

// handleTokens — список токенов без значений. Только оператору: управление
// доступом — не то, что показывают наблюдателю.
func (s *Server) handleTokens(w http.ResponseWriter, r *http.Request) {
	if roleOf(r.Context()) != RoleOperator {
		writeError(w, http.StatusForbidden, "токены видит только оператор")
		return
	}
	current := tokenOf(r.Context())

	out := []tokenView{}
	for _, role := range []string{RoleOperator, RoleViewer} {
		if !s.hasEnvToken(role) {
			continue
		}
		id := envTokenPrefix + role
		out = append(out, tokenView{
			ID: id, Name: "ARCHIKON_TOKEN_" + strings.ToUpper(role), Role: role, Source: "env",
			Current: current == id,
		})
	}

	rows, err := s.DB.QueryContext(r.Context(),
		`SELECT id, name, role, created_at, last_used_at, revoked_at
		   FROM S_ApiTokens ORDER BY revoked_at IS NOT NULL, created_at DESC`)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	for rows.Next() {
		var (
			item              tokenView
			created           time.Time
			lastUsed, revoked sql.NullTime
		)
		if err := rows.Scan(&item.ID, &item.Name, &item.Role, &created, &lastUsed, &revoked); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		item.Source = "db"
		item.CreatedAt = utcPtr(sql.NullTime{Time: created, Valid: true})
		item.LastUsedAt = utcPtr(lastUsed)
		item.RevokedAt = utcPtr(revoked)
		item.Current = item.ID == current
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleCreateToken выпускает токен. Значение уходит в ответ один раз — в базе
// остаётся только хеш, восстановить токен нельзя, только выпустить новый.
func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
		Role string `json:"role"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "не разобрать запрос")
		return
	}
	body.Name = strings.TrimSpace(body.Name)
	if body.Name == "" || len([]rune(body.Name)) > 64 {
		writeError(w, http.StatusBadRequest, "имя токена — от 1 до 64 символов: по нему его узнают в списке")
		return
	}
	if body.Role != RoleOperator && body.Role != RoleViewer {
		writeError(w, http.StatusBadRequest, "роль — operator или viewer")
		return
	}

	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	token := "ark_" + hex.EncodeToString(raw)
	id := uuid.NewString()
	if _, err := s.DB.ExecContext(r.Context(),
		`INSERT INTO S_ApiTokens (id, name, role, token_hash) VALUES (?,?,?,?)`,
		id, body.Name, body.Role, hashToken(token)); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.logf("роль %s: выпущен токен «%s» (%s)", roleOf(r.Context()), body.Name, body.Role)
	writeJSON(w, http.StatusCreated, map[string]string{
		"id": id, "name": body.Name, "role": body.Role, "token": token,
	})
}

// handleRevokeToken отзывает токен. Последний действующий токен оператора не
// отзывается: иначе изменить что-либо в инстансе стало бы нечем до
// перезапуска с переменной окружения.
func (s *Server) handleRevokeToken(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if strings.HasPrefix(id, envTokenPrefix) {
		writeError(w, http.StatusConflict, "токен задан окружением службы — уберите переменную и перезапустите")
		return
	}

	var (
		name, role string
		revoked    sql.NullTime
	)
	err := s.DB.QueryRowContext(r.Context(),
		`SELECT name, role, revoked_at FROM S_ApiTokens WHERE id = ?`, id).Scan(&name, &role, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "токен не найден")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if revoked.Valid {
		writeJSON(w, http.StatusOK, map[string]string{"id": id})
		return
	}
	if role == RoleOperator && !s.hasEnvToken(RoleOperator) {
		var others int
		if err := s.DB.QueryRowContext(r.Context(),
			`SELECT COUNT(*) FROM S_ApiTokens WHERE role = 'operator' AND revoked_at IS NULL AND id <> ?`,
			id).Scan(&others); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if others == 0 {
			writeError(w, http.StatusConflict,
				"это последний действующий токен оператора — сначала выпустите другой, иначе менять инстанс станет нечем")
			return
		}
	}

	if _, err := s.DB.ExecContext(r.Context(),
		`UPDATE S_ApiTokens SET revoked_at = CURRENT_TIMESTAMP WHERE id = ?`, id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.logf("роль %s: отозван токен «%s» (%s)", roleOf(r.Context()), name, role)
	writeJSON(w, http.StatusOK, map[string]string{"id": id})
}

func (s *Server) hasEnvToken(role string) bool {
	for _, r := range s.Tokens {
		if r == role {
			return true
		}
	}
	return false
}

func utcPtr(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	at := t.Time.UTC()
	return &at
}
