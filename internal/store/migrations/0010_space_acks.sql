-- Место в хранилищах и квитирование алертов (design-doc §0.1, v1.13).

-- Последний замер места: свободно, всего, ошибка доступа. Замер дорогой (у S3
-- с квотой — перебор объектов), поэтому делается фоном, а список хранилищ
-- отдаёт запомненное. Регистр, а не документ: значение перезаписывается.
CREATE TABLE S_DestinationSpace (
    destination_ref TEXT PRIMARY KEY,
    free_bytes      INTEGER,          -- NULL — без квоты (неограниченно)
    total_bytes     INTEGER,          -- NULL — без квоты
    error           TEXT,             -- замер не удался: нет доступа, нет бакета
    checked_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (destination_ref) REFERENCES R_Destinations(id)
);

-- «Увидел, занимаюсь»: отдельный факт рядом с алертом, сам алерт неизменен.
-- Governance квитируется, но не скрывается (инв. 26).
CREATE TABLE D_AlertAcks (
    alert_ref TEXT PRIMARY KEY,
    acked_by  TEXT NOT NULL,          -- имя токена или переменной окружения
    acked_at  TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (alert_ref) REFERENCES D_Alerts(id)
);
