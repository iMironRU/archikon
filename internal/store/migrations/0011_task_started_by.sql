-- Кто запустил задачу (design-doc §0.1, v1.14): планировщик или оператор
-- («снять сейчас»). Прежние задачи — по расписанию: других тогда не было.
ALTER TABLE D_BackupTasks ADD COLUMN started_by TEXT NOT NULL DEFAULT 'schedule';
