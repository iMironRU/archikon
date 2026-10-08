-- Самопроверка готовности (design-doc §0.1, v1.18; мастер §11.6): итог
-- последней проверки базы — сможет ли Архикон снять копию. Наблюдение, а не
-- намерение: в журнал не идёт, перезаписывается каждой проверкой.
CREATE TABLE S_SourceReadiness (
    source_ref   TEXT PRIMARY KEY,
    status       TEXT NOT NULL,             -- OK | DEGRADED | ERROR
    method       TEXT NOT NULL DEFAULT '',  -- реализация, которой проверяли
    reasons_json TEXT NOT NULL DEFAULT '[]',
    checked_at   TIMESTAMP NOT NULL
);
