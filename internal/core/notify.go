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
const notifyBatch = 500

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
	now := time.Now().UTC()
	for _, g := range groupDeliveries(queue) {
		if ctx.Err() != nil {
			return rep, ctx.Err()
		}
		// Свежая группа ждёт тишины (v1.27): массовый сбой поднимает алерты
		// не разом, а по мере задач — склеиваем, пока поток не утих.
		if g.fresh && now.Sub(g.newest) < notifyQuiet && now.Sub(g.oldest) < notifyHoldMax {
			continue
		}
		b, ok := channels[g.channelID]
		if !ok {
			b.plugin, b.creds, b.err = n.Notifier(ctx, g.channelID)
			channels[g.channelID] = b
		}
		sendErr := b.err
		if sendErr == nil {
			msg := g.message(instance)
			sendCtx, cancel := context.WithTimeout(ctx, time.Minute)
			sendErr = b.plugin.Send(sendCtx, msg, b.creds)
			cancel()
		}
		for _, d := range g.items {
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
	}
	return rep, nil
}

// notifyQuiet и notifyHoldMax — склейка (v1.27): свежая группа уходит, когда
// новейшему алерту в ней ≥ notifyQuiet или старейшему ≥ notifyHoldMax.
const (
	notifyQuiet   = 2 * time.Minute
	notifyHoldMax = 10 * time.Minute
)

// due — доставка к отправке: алерт и канал.
type due struct {
	alertID, channelID, class, typ, severity, payload, source string
	attempts                                                  int
	at                                                        time.Time
}

// deliveryGroup — что уходит одним сообщением: канал + тип + класс;
// governance — всегда по одному (инв. 26).
type deliveryGroup struct {
	channelID      string
	items          []due
	fresh          bool // ни одной попытки ещё не было
	oldest, newest time.Time
}

func groupDeliveries(queue []due) []*deliveryGroup {
	var order []*deliveryGroup
	byKey := map[string]*deliveryGroup{}
	for _, d := range queue {
		key := d.channelID + "\x00" + d.typ + "\x00" + d.class
		if d.class == sdk.ClassGovernance {
			key += "\x00" + d.alertID
		}
		g, ok := byKey[key]
		if !ok {
			g = &deliveryGroup{channelID: d.channelID, fresh: true, oldest: d.at, newest: d.at}
			byKey[key] = g
			order = append(order, g)
		}
		g.items = append(g.items, d)
		if d.attempts > 0 {
			g.fresh = false
		}
		if d.at.Before(g.oldest) {
			g.oldest = d.at
		}
		if d.at.After(g.newest) {
			g.newest = d.at
		}
	}
	return order
}

func (g *deliveryGroup) message(instance string) sdk.Message {
	decode := func(d due) map[string]any {
		var p map[string]any
		_ = json.Unmarshal([]byte(d.payload), &p)
		return p
	}
	if len(g.items) == 1 {
		d := g.items[0]
		return AlertMessage(d.alertID, d.class, d.typ, d.severity, decode(d), d.source, instance, d.at)
	}
	items := make([]GroupItem, len(g.items))
	for i, d := range g.items {
		items[i] = GroupItem{Source: d.source, Body: AlertBody(d.typ, decode(d)), Severity: d.severity}
	}
	first := g.items[0]
	return GroupMessage(first.alertID, first.class, first.typ, items, instance, g.newest)
}

// GroupItem — один алерт в склеенном сообщении.
type GroupItem struct {
	Source, Body, Severity string
}

// groupListMax — сколько баз перечислять в склеенном сообщении.
const groupListMax = 10

// GroupMessage — одно сообщение на группу однотипных алертов (v1.27):
// «Задача бэкапа упала — 50 баз», общая причина, если она одна, и список.
func GroupMessage(id, class, typ string, items []GroupItem, instance string, at time.Time) sdk.Message {
	title := AlertTitle(typ)
	severity := sdk.SeverityLow
	rank := map[string]int{sdk.SeverityLow: 0, sdk.SeverityMedium: 1, sdk.SeverityHigh: 2}
	same := true
	for _, it := range items {
		if rank[it.Severity] > rank[severity] {
			severity = it.Severity
		}
		if it.Body != items[0].Body {
			same = false
		}
	}
	count := fmt.Sprintf("%d %s", len(items), pluralRu(len(items), "алерт", "алерта", "алертов"))
	if items[0].Source != "" {
		count = fmt.Sprintf("%d %s", len(items), pluralRu(len(items), "база", "базы", "баз"))
	}
	var lines []string
	if same && items[0].Body != "" {
		lines = append(lines, "У всех: "+items[0].Body)
	}
	for i, it := range items {
		if i == groupListMax {
			lines = append(lines, fmt.Sprintf("…и ещё %d", len(items)-groupListMax))
			break
		}
		line := "• " + orDash(it.Source)
		if !same && it.Body != "" {
			line += " — " + it.Body
		}
		lines = append(lines, line)
	}
	return sdk.Message{
		ID:        id,
		Class:     class,
		Severity:  severity,
		Subject:   title + " — " + count,
		BodyPlain: strings.Join(lines, "\n"),
		Payload: map[string]string{
			sdk.PayloadType:     typ,
			sdk.PayloadTitle:    title,
			sdk.PayloadClass:    ClassWord(class),
			sdk.PayloadSeverity: SeverityWord(severity),
			sdk.PayloadSource:   count,
			sdk.PayloadInstance: instance,
			sdk.PayloadAt:       at.UTC().Format(time.RFC3339),
		},
	}
}

func pluralRu(n int, one, few, many string) string {
	n %= 100
	switch {
	case n >= 11 && n <= 14:
		return many
	case n%10 == 1:
		return one
	case n%10 >= 2 && n%10 <= 4:
		return few
	}
	return many
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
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
