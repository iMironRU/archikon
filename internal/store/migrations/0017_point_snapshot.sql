-- Как снята копия: файловым базам 1С «тихий» снимок недоступен (v1.40).
--
-- Снимок тома — crash-consistent: данные согласованы на уровне файловой
-- системы, но база могла быть в середине записи. Оператору нужно знать это
-- ДО восстановления, а не после: отсюда три поля и никаких догадок.
ALTER TABLE R_RecoveryPoints ADD COLUMN snapshot_mode   TEXT;   -- 'crash-consistent' | NULL
ALTER TABLE R_RecoveryPoints ADD COLUMN snapshot_paused INTEGER NOT NULL DEFAULT 0;
ALTER TABLE R_RecoveryPoints ADD COLUMN snapshot_in_use INTEGER NOT NULL DEFAULT 0;
