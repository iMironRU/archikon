package sdk

import "context"

// Класс алерта различает адресата (инв. 26). Governance не глушится.
const (
	ClassOperational = "OPERATIONAL"
	ClassGovernance  = "GOVERNANCE"
	ClassInfo        = "INFO"
)

const (
	SeverityHigh   = "HIGH"
	SeverityMedium = "MEDIUM"
	SeverityLow    = "LOW"
)

// Типы каналов MVP.
const (
	NotifierEmail    = "email"
	NotifierTelegram = "telegram"
	NotifierMAX      = "max"
	NotifierWebPush  = "web_push"
)

type NotifierManifest struct {
	PluginType      string `json:"plugin_type"`
	RichFormat      bool   `json:"rich_format"` // плагин рендерит САМ
	Attachments     bool   `json:"attachments"`
	DeliveryReceipt bool   `json:"delivery_receipt"`
	RateLimited     bool   `json:"rate_limited"`
}

// Message — структурированное сообщение от ядра. Ядро не знает, как рендерить
// под Telegram: оно даёт факты, плагин рендерит под свой формат (§9.3 мастера).
type Message struct {
	ID         string
	Class      string // уже отфильтровано ядром по подписке канала
	Severity   string
	Subject    string
	BodyPlain  string // ОБЯЗАТЕЛЬНЫЙ fallback
	BodyRich   string // если RichFormat
	Payload    map[string]string
	Attachment []byte
}

// NotifierPlugin — контракт канала уведомлений.
// Упал → очередь ретрая; бэкап от этого не страдает.
type NotifierPlugin interface {
	Manifest() NotifierManifest
	Send(ctx context.Context, msg Message, config []byte) error
}
