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
	// NotifierWebhook — POST на произвольный HTTP-адрес: единственный канал,
	// который работает в закрытом контуре без выхода наружу.
	NotifierWebhook = "webhook"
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
//
// Плагин поднимается из описания канала без секретов (адрес сервера, чат,
// получатели — JSON, как endpoint хранилища; проверяется при создании, без
// сети), секреты (пароль SMTP, токен бота) приходят в Send из S_Secrets —
// как креды хранилища (v1.26). Ни секреты, ни тело ответа сервера с ними
// в текст ошибки не попадают.
type NotifierPlugin interface {
	Manifest() NotifierManifest
	Send(ctx context.Context, msg Message, creds []byte) error
}

// Поля Message.Payload, которые ядро заполняет всегда (v1.26): плагин может
// рендерить из них, не разбирая BodyPlain.
const (
	PayloadType     = "type"     // код алерта (BACKUP_FAILED, …) или TEST
	PayloadTitle    = "title"    // заголовок словами: «Копия не снялась»
	PayloadClass    = "class"    // класс словами: «операционный» / «governance» / «инфо»
	PayloadSeverity = "severity" // важность словами: «важно» / «внимание» / «к сведению»
	PayloadSource   = "source"   // имя базы, если алерт о базе
	PayloadInstance = "instance" // имя машины инстанса Архикона
	PayloadAt       = "at"       // когда случилось, RFC 3339
)
