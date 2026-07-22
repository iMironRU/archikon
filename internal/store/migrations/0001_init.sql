-- Архикон — начальная схема.
-- Основание: archikon-design-doc.md §1. Ссылки «инв. N» — на archikon.md §4.
-- Префиксы: R_ — справочники, D_ — документы (неизменяемые факты), S_ — регистры.

PRAGMA foreign_keys = ON;

-- ─── 1.1 Журнал намерений (append-only, инв. 13) ─────────────────────────────
CREATE TABLE S_IntentJournal (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    event_time  TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    entity_type TEXT NOT NULL,   -- 'Policy'|'Destination'|'Channel'|'SourceDesired'|'Mask'
    entity_id   TEXT NOT NULL,
    action      TEXT NOT NULL,   -- 'CREATE'|'UPDATE'|'DELETE'
    payload     TEXT NOT NULL    -- JSON desired-state, БЕЗ секретов
);

-- ─── 1.2 Справочники ─────────────────────────────────────────────────────────
-- Политики: forward-only версии. PK составной — иначе версии не сохранить.
CREATE TABLE R_Policies (
    id                 TEXT NOT NULL,
    version            INTEGER NOT NULL,
    name               TEXT NOT NULL,
    is_active          INTEGER NOT NULL DEFAULT 1,
    cron_schedule      TEXT NOT NULL,
    timezone           TEXT NOT NULL DEFAULT 'UTC',
    method_class       TEXT NOT NULL,  -- 'PHYSICAL'|'LOGICAL'|'SNAPSHOT'
    retention_preset   TEXT NOT NULL,  -- 'SIMPLE'|'GFS_CLASSIC'|'LONG'|'CUSTOM'
    retention_gfs      TEXT NOT NULL,  -- JSON {daily:7, weekly:4, monthly:12}
    verification_rules TEXT NOT NULL,  -- JSON {deep_verify_days:7, sampling:'ALL'|'SAMPLE'}
    encryption_enabled INTEGER NOT NULL DEFAULT 1,
    naming_template    TEXT NOT NULL DEFAULT '{base}_{date}_{time}_{short}',
    destinations_json  TEXT NOT NULL,  -- JSON [dest_id] — ссылается, не владеет
    channels_json      TEXT NOT NULL,  -- JSON [channel_id]
    created_at         TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (id, version)
);

CREATE TABLE R_Destinations (
    id                  TEXT PRIMARY KEY,
    name                TEXT NOT NULL,
    plugin_type         TEXT NOT NULL,  -- 'local'|'s3'|'sftp'|'ftp'|'yandex_disk'
    connection_endpoint TEXT NOT NULL,  -- JSON БЕЗ секретов (креды → S_Secrets)
    capabilities_json   TEXT NOT NULL,  -- манифест плагина
    throttle_bps        INTEGER         -- троттлинг — свойство транспорта, не политики
);

CREATE TABLE R_NotificationChannels (
    id                 TEXT PRIMARY KEY,
    name               TEXT NOT NULL,
    plugin_type        TEXT NOT NULL,  -- 'email'|'telegram'|'max'|'web_push'
    subscribed_classes TEXT NOT NULL   -- JSON ['OPERATIONAL','GOVERNANCE','INFO']
);

-- Источники (инв. 6: native_id присвоен нами, не заимствован).
CREATE TABLE R_Sources (
    native_id             TEXT PRIMARY KEY,
    name                  TEXT NOT NULL,
    source_type           TEXT NOT NULL,  -- 'FILE'|'CLIENT_SERVER'
    engine                TEXT NOT NULL,  -- 'MSSQL'|'POSTGRESQL'|'NONE'
    -- role/lineage_ref — ПРОЕКЦИЯ над D_LineageRecognitions (§5.5 design-doc),
    -- в UI напрямую не правится.
    role                  TEXT NOT NULL DEFAULT 'ORIGINAL',  -- 'ORIGINAL'|'COPY'|'FORK'
    lineage_ref           TEXT,
    -- ВНЕ контура идентичности: дрейф 1С-адреса событий распознавания не порождает.
    connection_1c         TEXT,
    connection_db         TEXT,
    -- В контуре идентичности: только СУБД-адрес / файловый путь (инв. 11).
    normalized_coordinate TEXT NOT NULL,
    coordinate_form       TEXT NOT NULL,  -- 'LOCAL_PATH'|'UNC'|'SQL'
    lineage_fingerprint   TEXT,           -- family_guid (MSSQL) | NULL (1С/PG = native_id)
    data_category         TEXT NOT NULL DEFAULT 'PDN',  -- 'PDN'|'NON_PDN'
    status                TEXT NOT NULL DEFAULT 'DISCOVERED',
        -- 'DISCOVERED'|'OK'|'DEGRADED'|'LOST'|'DISPLACED'|'PARKED'|'IGNORED'|'ABSORBED'
    active_policy_id      TEXT,
    active_policy_version INTEGER,
    last_scan_at          TIMESTAMP,
    FOREIGN KEY (lineage_ref) REFERENCES R_Sources(native_id) ON DELETE SET NULL,
    FOREIGN KEY (active_policy_id, active_policy_version)
        REFERENCES R_Policies(id, version)
);

-- ─── 1.3 Документы (неизменяемые) ────────────────────────────────────────────
CREATE TABLE D_BackupTasks (
    id                TEXT PRIMARY KEY,
    source_ref        TEXT NOT NULL,
    policy_id         TEXT NOT NULL,
    policy_version    INTEGER NOT NULL,
    start_time        TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    end_time          TIMESTAMP,
    status            TEXT NOT NULL,  -- 'RUNNING'|'SUCCESS'|'FAILED'
    step_log          TEXT,
    created_point_ref TEXT,
    FOREIGN KEY (source_ref) REFERENCES R_Sources(native_id)
);
-- Инв. 22: не более одной активной задачи на источник.
CREATE UNIQUE INDEX UQ_ActiveTask_PerSource
    ON D_BackupTasks(source_ref) WHERE status = 'RUNNING';

-- Точки: справочник (существительное-результат), неистребимы через состояние (инв. 1, 5).
CREATE TABLE R_RecoveryPoints (
    id               TEXT PRIMARY KEY,
    source_ref       TEXT NOT NULL,   -- по идентичности, НЕ по координате (инв. 2)
    task_ref         TEXT NOT NULL,   -- происхождение, не владение
    class_type       TEXT NOT NULL,   -- 'PHYSICAL'|'LOGICAL'|'SNAPSHOT' — всегда FULL (инв. 3)
    destination_ref  TEXT NOT NULL,
    artifact_key     TEXT NOT NULL,   -- непрозрачен для плагина; иерархию строит ядро
    artifact_hash    TEXT NOT NULL,
    artifact_size    INTEGER NOT NULL,
    trust_status     TEXT NOT NULL DEFAULT 'UNCONFIRMED',  -- ⇄ 'CONFIRMED' (обратим, инв. 21)
    artifact_state   TEXT NOT NULL DEFAULT 'ALIVE',        -- → 'EXPIRED' (запись не удаляем)
    meta_yml_written INTEGER NOT NULL DEFAULT 0,           -- маркер завершённости (инв. 4)
    -- GFS-флаги: проставляются ОДИН РАЗ при закрытии задачи по версии политики.
    -- Смена политики НЕ ретроактивна: старые точки доживают по своим флагам.
    is_daily_keep    INTEGER NOT NULL DEFAULT 1,
    is_weekly_keep   INTEGER NOT NULL DEFAULT 0,
    is_monthly_keep  INTEGER NOT NULL DEFAULT 0,
    retention_frozen INTEGER NOT NULL DEFAULT 0,  -- 1 при списании источника / merge
    pinned           INTEGER NOT NULL DEFAULT 0,  -- ручной pin: вечный архив
    expiration_date  TIMESTAMP,
    created_at       TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (source_ref)      REFERENCES R_Sources(native_id),  -- БЕЗ каскада (инв. 5)
    FOREIGN KEY (destination_ref) REFERENCES R_Destinations(id),
    FOREIGN KEY (task_ref)        REFERENCES D_BackupTasks(id)
);

CREATE TABLE D_Restores (
    id                TEXT PRIMARY KEY,
    point_ref         TEXT NOT NULL,
    initiator_user    TEXT NOT NULL,
    target_coordinate TEXT NOT NULL,  -- JSON, полиморфно
    -- Заполняется ЯДРОМ после прогона дерева (инв. 19) — стратегия отдаёт лишь сырьё.
    recognized_type   TEXT,           -- 'ROLLBACK'|'RENAME'|'FORK'|'OVERWRITE'
    replacement_mode  TEXT NOT NULL,  -- 'SAFE_NEW_INSTANCE'|'DESTRUCTIVE_OVERWRITE'
    idempotency_key   TEXT UNIQUE NOT NULL,
    status            TEXT NOT NULL,  -- 'PENDING'|'RUNNING'|'SUCCESS'|'FAILED'|'CANCELLED'
    created_at        TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (point_ref) REFERENCES R_RecoveryPoints(id)
);

-- Источник правды для R_Sources.role / lineage_ref (инв. 12: решает оператор).
CREATE TABLE D_LineageRecognitions (
    id                TEXT PRIMARY KEY,
    source_ref        TEXT NOT NULL,  -- Y
    lineage_ref       TEXT NOT NULL,  -- X
    nature            TEXT NOT NULL,  -- 'COPY'|'FORK'
    detection_method  TEXT NOT NULL,  -- 'CREATED_BY_ARCHIKON'|'DETECTED_BY_SCANNER'
    operator_decision TEXT NOT NULL,  -- 'PENDING'|'ADOPT'|'REJECT'|'KEEP_PARKED'
    decided_at        TIMESTAMP,
    created_at        TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (source_ref)  REFERENCES R_Sources(native_id),
    FOREIGN KEY (lineage_ref) REFERENCES R_Sources(native_id)
);

-- Учётный акт, НЕ data-merge (инв. 20).
CREATE TABLE D_LineageMerges (
    id                 TEXT PRIMARY KEY,
    lineage_a_ref      TEXT NOT NULL,  -- закрывается → status='ABSORBED'
    lineage_b_ref      TEXT NOT NULL,  -- наследник
    merge_date         TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    freeze_retention_a INTEGER NOT NULL DEFAULT 1,
    FOREIGN KEY (lineage_a_ref) REFERENCES R_Sources(native_id),
    FOREIGN KEY (lineage_b_ref) REFERENCES R_Sources(native_id)
);

-- Связь алерт↔канал НЕ хранится: маршрутизация динамическая по подпискам.
CREATE TABLE D_Alerts (
    id           TEXT PRIMARY KEY,
    alert_class  TEXT NOT NULL,  -- 'OPERATIONAL'|'GOVERNANCE'|'INFO' (инв. 26)
    alert_type   TEXT NOT NULL,
    severity     TEXT NOT NULL,  -- 'HIGH'|'MEDIUM'|'LOW'
    source_ref   TEXT,
    payload_json TEXT NOT NULL,
    created_at   TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (source_ref) REFERENCES R_Sources(native_id)
);

-- ─── 1.4 Регистры ────────────────────────────────────────────────────────────
-- DEK вне артефакта и вне точки: разрешает конфликт «ротация ключа vs WORM» (инв. 27).
CREATE TABLE S_PointKeys (
    point_id               TEXT PRIMARY KEY,
    wrapped_dek            BLOB NOT NULL,
    master_key_fingerprint TEXT NOT NULL,
    rewrapped_at           TIMESTAMP,
    FOREIGN KEY (point_id) REFERENCES R_RecoveryPoints(id) ON DELETE CASCADE
);

-- История координат: нужна временная ось, питается observed-событиями сканера.
CREATE TABLE S_CoordinateHistory (
    id                    INTEGER PRIMARY KEY AUTOINCREMENT,
    native_id             TEXT NOT NULL,
    normalized_coordinate TEXT NOT NULL,
    coordinate_form       TEXT NOT NULL,
    observed_from         TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    observed_to           TIMESTAMP,  -- NULL = текущая
    FOREIGN KEY (native_id) REFERENCES R_Sources(native_id)
);

-- Память привязок координата↔id: ответ оператора запоминается, повтор не дёргает.
CREATE TABLE S_CoordinateBindings (
    normalized_coordinate TEXT PRIMARY KEY,
    native_id             TEXT NOT NULL,
    confirmed_by_operator INTEGER NOT NULL DEFAULT 0,
    confirmed_at          TIMESTAMP,
    FOREIGN KEY (native_id) REFERENCES R_Sources(native_id)
);

-- ─── 1.5 Секреты (envelope под KEK из passphrase; в git-экспорт не попадают) ──
CREATE TABLE S_Secrets (
    id                     TEXT PRIMARY KEY,
    scope                  TEXT NOT NULL,  -- 'DESTINATION'|'DB_BACKUP_USER'|'CHANNEL'
    owner_ref              TEXT NOT NULL,
    encrypted_value        BLOB NOT NULL,
    master_key_fingerprint TEXT NOT NULL,
    updated_at             TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- ─── 1.6 Индексы ─────────────────────────────────────────────────────────────
CREATE INDEX IDX_Points_Source     ON R_RecoveryPoints(source_ref, expiration_date);
CREATE INDEX IDX_Points_Restorable ON R_RecoveryPoints(artifact_state, trust_status, meta_yml_written);
CREATE INDEX IDX_Points_Rotation   ON R_RecoveryPoints(is_daily_keep, is_weekly_keep, is_monthly_keep, retention_frozen, pinned);
CREATE INDEX IDX_Tasks_Source      ON D_BackupTasks(source_ref, status);
CREATE INDEX IDX_CoordHist_Lookup  ON S_CoordinateHistory(normalized_coordinate, observed_to);
CREATE INDEX IDX_Alerts_Class      ON D_Alerts(alert_class, created_at);

-- ─── 1.7 Проекция: КаталогТочек (VIEW, не таблица — инв. 1) ──────────────────
-- WORM-исключение: на immutable точка может быть EXPIRED логически, но физически
-- жива → фактическую доступность даёт check_integrity.
CREATE VIEW V_Catalog AS
SELECT p.*, d.plugin_type,
       CASE WHEN p.artifact_state = 'ALIVE'
             AND p.trust_status   = 'CONFIRMED'
             AND p.meta_yml_written = 1
            THEN 1 ELSE 0 END AS restorable
FROM R_RecoveryPoints p
JOIN R_Destinations d ON d.id = p.destination_ref;
