package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/archikon/archikon/internal/crypto"
	"github.com/archikon/archikon/internal/notify/email"
	maxbot "github.com/archikon/archikon/internal/notify/max"
	"github.com/archikon/archikon/internal/notify/telegram"
	"github.com/archikon/archikon/internal/notify/webhook"
	"github.com/archikon/archikon/pkg/sdk"
)

// ErrChannelMissing — канала нет в проекции.
var ErrChannelMissing = errors.New("канал уведомлений не найден")

// BuildNotifier поднимает плагин канала из описания без секретов (v1.26).
// Сети не трогает: кривое описание — ошибка сразу, при создании канала.
func BuildNotifier(pluginType string, config json.RawMessage) (sdk.NotifierPlugin, error) {
	if len(config) == 0 {
		config = json.RawMessage("{}")
	}
	switch pluginType {
	case sdk.NotifierEmail:
		return email.New(config)
	case sdk.NotifierTelegram:
		return telegram.New(config)
	case sdk.NotifierMAX:
		return maxbot.New(config)
	case sdk.NotifierWebhook:
		return webhook.New(config)
	}
	return nil, fmt.Errorf("%w: канал %q", ErrUnknownPlugin, pluginType)
}

// Notifiers — плагины каналов с секретами из S_Secrets; для ядра
// (core.Notifiers). Без кэша: каналов мало, проход раз в полминуты.
type Notifiers struct {
	DB      *sql.DB
	Secrets Secrets
}

// Notifier — плагин канала и его секреты.
func (n Notifiers) Notifier(ctx context.Context, channelID string) (sdk.NotifierPlugin, []byte, error) {
	var pluginType, config string
	err := n.DB.QueryRowContext(ctx,
		`SELECT plugin_type, config_json FROM R_NotificationChannels WHERE id = ?`, channelID).Scan(&pluginType, &config)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, fmt.Errorf("%w: %s", ErrChannelMissing, channelID)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("прочитать канал %s: %w", channelID, err)
	}
	plugin, err := BuildNotifier(pluginType, json.RawMessage(config))
	if err != nil {
		return nil, nil, fmt.Errorf("поднять канал %s: %w", channelID, err)
	}
	creds, err := n.Secrets.Secret(ctx, crypto.ScopeChannel, channelID)
	if err != nil && !errors.Is(err, crypto.ErrSecretNotFound) {
		return nil, nil, fmt.Errorf("секреты канала %s: %w", channelID, err)
	}
	return plugin, creds, nil
}
