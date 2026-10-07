-- Итог фонового восстановления (design-doc §0.1, v1.12).
--
-- Восстановление больше не держит HTTP-запрос: итог и причину отказа клиент
-- читает из документа, поэтому они хранятся рядом со статусом.
ALTER TABLE D_Restores ADD COLUMN finished_at TIMESTAMP;
ALTER TABLE D_Restores ADD COLUMN error TEXT;
