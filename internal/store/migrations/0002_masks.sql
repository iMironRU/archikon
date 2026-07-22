-- Маски исключения — часть намерения (инв. 14).
-- Сам факт «источник исключён» НЕ хранится: это маска × inventory, вычисляется
-- на лету. Хранится только правило, заданное оператором.

CREATE TABLE R_ExclusionMasks (
    id         TEXT PRIMARY KEY,
    name       TEXT NOT NULL,
    pattern    TEXT NOT NULL,  -- glob по нормализованной координате или имени базы
    applies_to TEXT NOT NULL DEFAULT 'NAME',  -- 'NAME'|'COORDINATE'
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);
