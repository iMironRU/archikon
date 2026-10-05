-- Токены доступа и настройки инстанса (design-doc §0.1, v1.11).

-- Токены API. Только хеш: сам токен показывается один раз при выпуске.
-- Учётные данные — в журнал намерений и git-экспорт не пишутся; в самобэкап
-- попадают хешами. Отзыв — отметка, строка остаётся для аудита.
CREATE TABLE S_ApiTokens (
    id           TEXT PRIMARY KEY,
    name         TEXT NOT NULL,
    role         TEXT NOT NULL CHECK (role IN ('viewer','operator')),
    token_hash   TEXT NOT NULL UNIQUE,
    created_at   TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_used_at TIMESTAMP,
    revoked_at   TIMESTAMP
);

-- Настройки инстанса — проекция события InstanceSetting журнала намерений
-- (новый тип сущности S_IntentJournal.entity_type).
CREATE TABLE R_InstanceSettings (
    key        TEXT PRIMARY KEY,
    value      TEXT NOT NULL,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);
