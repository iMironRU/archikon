-- Мастер-ключи инстанса (инв. 27).
--
-- Envelope: passphrase → KEK → мастер-ключ → DEK каждой точки.
-- Сам мастер-ключ лежит здесь завёрнутым в KEK; KEK не хранится нигде и живёт
-- только в памяти работающего инстанса. Отсюда режим LOCKED: намерение и ключи
-- на диске есть, а развернуть их без passphrase нельзя.
--
-- Ротация мастера — это re-wrap DEK'ов (мелкая операция), а не перешифровка
-- терабайтов: артефакт на WORM неприкосновенен, поэтому DEK и вынесен из него.
-- Старые записи не удаляются: ими развёрнуты DEK'и, до которых re-wrap ещё
-- не дошёл, и fingerprint в S_PointKeys указывает именно на них.

CREATE TABLE S_MasterKeys (
    fingerprint   TEXT PRIMARY KEY,     -- отпечаток мастер-ключа, не сам ключ
    wrapped_key   BLOB NOT NULL,        -- мастер-ключ под KEK
    kdf_salt      BLOB NOT NULL,
    kdf_params    TEXT NOT NULL,        -- JSON {n, r, p} — параметры на момент создания
    is_current    INTEGER NOT NULL DEFAULT 1,
    created_at    TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- Текущий мастер-ключ ровно один.
CREATE UNIQUE INDEX UQ_MasterKey_Current ON S_MasterKeys(is_current) WHERE is_current = 1;
