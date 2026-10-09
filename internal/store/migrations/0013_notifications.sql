-- Каналы уведомлений и доставка (design-doc §0.1, v1.26).
--
-- Канал: описание без секретов (config_json — SMTP-сервер и адреса, чат),
-- включён ли, с какого момента действует подписка: алерты, созданные раньше,
-- в канал не идут — включив канал, оператор не получает архив старого.
ALTER TABLE R_NotificationChannels ADD COLUMN config_json TEXT NOT NULL DEFAULT '{}';
ALTER TABLE R_NotificationChannels ADD COLUMN enabled INTEGER NOT NULL DEFAULT 1;
ALTER TABLE R_NotificationChannels ADD COLUMN subscribed_since TIMESTAMP;

-- Факт доставки алерта в канал. Наблюдение, а не намерение: в журнал не идёт.
-- Связь алерт↔канал как правило маршрутизации по-прежнему не хранится (§11):
-- здесь только «отправлено / ждёт повтора / не доставлено».
CREATE TABLE S_AlertDeliveries (
    alert_ref        TEXT NOT NULL,
    channel_ref      TEXT NOT NULL,
    status           TEXT NOT NULL DEFAULT 'PENDING',  -- PENDING | SENT | FAILED
    attempts         INTEGER NOT NULL DEFAULT 0,
    first_attempt_at TIMESTAMP,
    next_attempt_at  TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_error       TEXT,
    sent_at          TIMESTAMP,
    created_at       TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (alert_ref, channel_ref),
    FOREIGN KEY (alert_ref) REFERENCES D_Alerts(id)
);
CREATE INDEX IDX_Deliveries_Due ON S_AlertDeliveries(status, next_attempt_at);
CREATE INDEX IDX_Deliveries_Channel ON S_AlertDeliveries(channel_ref, status);
