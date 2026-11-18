-- Неизменяемость приёмника: что хранилище реально ответило про Object Lock.
--
-- IsImmutable в манифесте — обещание конфигурации («каждый объект пишется с
-- блокировкой»), а здесь — результат проверки: включён ли lock на бакете. Хранится
-- рядом с замером места, потому что обе вещи выясняются одной операцией «проверить
-- доступ» и обе нужны оператору до первой копии, а не после.
ALTER TABLE S_DestinationSpace ADD COLUMN immutable        INTEGER NOT NULL DEFAULT 0;
ALTER TABLE S_DestinationSpace ADD COLUMN immutable_mode   TEXT;
ALTER TABLE S_DestinationSpace ADD COLUMN immutable_days   INTEGER;
ALTER TABLE S_DestinationSpace ADD COLUMN immutable_reason TEXT;
