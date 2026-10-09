package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/archikon/archikon/pkg/sdk"
)

// Notifiers отдаёт ядру плагин канала и его секреты по идентификатору —
// как Destinations для хранилищ: ядро не знает, что за мессенджер под ним.
type Notifiers interface {
	Notifier(ctx context.Context, channelID string) (sdk.NotifierPlugin, []byte, error)
}

// DispatchReport — что сделал проход доставки.
type DispatchReport struct {
	Enqueued int // новых пар алерт↔канал в очереди
	Sent     int
	Retried  int // не ушло — повтор позже
	Failed   int // сдались: сутки без успеха
}

// notifyBatch — сколько сообщений отправлять за проход: остальное — в
// следующий, очередь не теряется.
const notifyBatch = 50

// notifyGiveUp — сколько пытаться доставить: дольше сутки — FAILED, виден на
// экране канала. Повтор после этого — дело оператора («проверить канал»).
const notifyGiveUp = 24 * time.Hour

// notifyBackoff — пауза перед повтором по номеру неудачной попытки.
var notifyBackoff = []time.Duration{
	time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour, 3 * time.Hour, 6 * time.Hour,
}

func backoffAfter(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	if attempts > len(notifyBackoff) {
		return notifyBackoff[len(notifyBackoff)-1]
	}
	return notifyBackoff[attempts-1]
}

// DispatchNotifications — проход доставки алертов в каналы (мастер §11,
// design-doc v1.26). Маршрутизация — по классу: каждому включённому каналу,
// подписанному на класс алерта, если алерт моложе подписки. Связь
// алерт↔канал сохраняется только как факт доставки. Сбой канала — повтор
// позже; бэкап от него не страдает.
func DispatchNotifications(ctx context.Context, db *sql.DB, n Notifiers, instance string) (DispatchReport, error) {
	var rep DispatchReport

	res, err := db.ExecContext(ctx,
		`INSERT OR IGNORE INTO S_AlertDeliveries (alert_ref, channel_ref, next_attempt_at)
		 SELECT a.id, c.id, CURRENT_TIMESTAMP
		   FROM D_Alerts a
		   JOIN R_NotificationChannels c
		     ON c.enabled = 1 AND c.subscribed_since IS NOT NULL AND a.created_at >= c.subscribed_since
		    AND EXISTS (SELECT 1 FROM json_each(c.subscribed_classes) WHERE json_each.value = a.alert_class)`)
	if err != nil {
		return rep, fmt.Errorf("поставить алерты в очередь доставки: %w", err)
	}
	if k, err := res.RowsAffected(); err == nil {
		rep.Enqueued = int(k)
	}

	type due struct {
		alertID, channelID, class, typ, severity, payload, source string
		attempts                                                  int
		at                                                        time.Time
	}
	rows, err := db.QueryContext(ctx,
		`SELECT d.alert_ref, d.channel_ref, d.attempts,
		        a.alert_class, a.alert_type, a.severity, a.payload_json, a.created_at,
		        COALESCE(s.name, '')
		   FROM S_AlertDeliveries d
		   JOIN D_Alerts a ON a.id = d.alert_ref
		   JOIN R_NotificationChannels c ON c.id = d.channel_ref AND c.enabled = 1
		   LEFT JOIN R_Sources s ON s.native_id = a.source_ref
		  WHERE d.status = 'PENDING' AND d.next_attempt_at <= CURRENT_TIMESTAMP
		  ORDER BY a.created_at
		  LIMIT ?`, notifyBatch)
	if err != nil {
		return rep, fmt.Errorf("выбрать доставки к отправке: %w", err)
	}
	var queue []due
	for rows.Next() {
		var d due
		if err := rows.Scan(&d.alertID, &d.channelID, &d.attempts, &d.class, &d.typ, &d.severity,
			&d.payload, &d.at, &d.source); err != nil {
			rows.Close()
			return rep, fmt.Errorf("разобрать доставку: %w", err)
		}
		queue = append(queue, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return rep, fmt.Errorf("выбрать доставки к отправке: %w", err)
	}

	type built struct {
		plugin sdk.NotifierPlugin
		creds  []byte
		err    error
	}
	channels := map[string]built{}
	for _, d := range queue {
		if ctx.Err() != nil {
			return rep, ctx.Err()
		}
		b, ok := channels[d.channelID]
		if !ok {
			b.plugin, b.creds, b.err = n.Notifier(ctx, d.channelID)
			channels[d.channelID] = b
		}
		sendErr := b.err
		if sendErr == nil {
			var payload map[string]any
			_ = json.Unmarshal([]byte(d.payload), &payload)
			msg := AlertMessage(d.alertID, d.class, d.typ, d.severity, payload, d.source, instance, d.at)
			sendCtx, cancel := context.WithTimeout(ctx, time.Minute)
			sendErr = b.plugin.Send(sendCtx, msg, b.creds)
			cancel()
		}
		if sendErr == nil {
			if _, err := db.ExecContext(ctx,
				`UPDATE S_AlertDeliveries
				    SET status = 'SENT', attempts = attempts + 1, sent_at = CURRENT_TIMESTAMP,
				        first_attempt_at = COALESCE(first_attempt_at, CURRENT_TIMESTAMP), last_error = NULL
				  WHERE alert_ref = ? AND channel_ref = ?`, d.alertID, d.channelID); err != nil {
				return rep, fmt.Errorf("отметить доставку: %w", err)
			}
			rep.Sent++
			continue
		}

		var status string
		if err := db.QueryRowContext(ctx,
			`UPDATE S_AlertDeliveries
			    SET attempts = attempts + 1,
			        first_attempt_at = COALESCE(first_attempt_at, CURRENT_TIMESTAMP),
			        last_error = ?,
			        next_attempt_at = datetime('now', ?),
			        status = CASE WHEN COALESCE(first_attempt_at, CURRENT_TIMESTAMP) <= datetime('now', ?)
			                      THEN 'FAILED' ELSE 'PENDING' END
			  WHERE alert_ref = ? AND channel_ref = ?
			 RETURNING status`,
			truncateRunes(sendErr.Error(), 500),
			fmt.Sprintf("+%d seconds", int(backoffAfter(d.attempts+1).Seconds())),
			fmt.Sprintf("-%d seconds", int(notifyGiveUp.Seconds())),
			d.alertID, d.channelID).Scan(&status); err != nil {
			return rep, fmt.Errorf("отметить неудачную доставку: %w", err)
		}
		if status == "FAILED" {
			rep.Failed++
		} else {
			rep.Retried++
		}
	}
	return rep, nil
}

// AlertMessage — сообщение для канала из алерта: заголовок и текст — те же,
// что на экране «Алерты»; поля Payload — для разметки плагина (§4.3).
func AlertMessage(id, class, typ, severity string, payload map[string]any, source, instance string, at time.Time) sdk.Message {
	title := AlertTitle(typ)
	body := AlertBody(typ, payload)
	// Имя базы — в заголовке и в Payload (подпись плагина); в тексте не повторяем.
	var lines []string
	if body != "" {
		lines = append(lines, body)
	}
	if class == sdk.ClassGovernance {
		lines = append(lines, "Класс governance: данные оказались там, где их не было, — такие события не глушатся.")
	}
	fields := map[string]string{
		sdk.PayloadType:     typ,
		sdk.PayloadTitle:    title,
		sdk.PayloadClass:    ClassWord(class),
		sdk.PayloadSeverity: SeverityWord(severity),
		sdk.PayloadInstance: instance,
		sdk.PayloadAt:       at.UTC().Format(time.RFC3339),
	}
	if source != "" {
		fields[sdk.PayloadSource] = source
	}
	subject := title
	if source != "" {
		subject += " — " + source
	}
	return sdk.Message{
		ID:        id,
		Class:     class,
		Severity:  severity,
		Subject:   subject,
		BodyPlain: strings.Join(lines, "\n"),
		Payload:   fields,
	}
}

// TestMessage — проверочное сообщение канала: дошло — канал настроен.
func TestMessage(instance string, now time.Time) sdk.Message {
	return sdk.Message{
		ID:        fmt.Sprintf("test-%d", now.UnixNano()),
		Class:     sdk.ClassInfo,
		Severity:  sdk.SeverityLow,
		Subject:   AlertTitle(AlertTypeTest),
		BodyPlain: "Если вы это читаете — канал настроен: сюда будут приходить алерты Архикона по классам подписки.",
		Payload: map[string]string{
			sdk.PayloadType:     AlertTypeTest,
			sdk.PayloadTitle:    AlertTitle(AlertTypeTest),
			sdk.PayloadClass:    ClassWord(sdk.ClassInfo),
			sdk.PayloadSeverity: SeverityWord(sdk.SeverityLow),
			sdk.PayloadInstance: instance,
			sdk.PayloadAt:       now.UTC().Format(time.RFC3339),
		},
	}
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
