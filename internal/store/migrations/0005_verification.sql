-- Отметки о проверках точки.
--
-- Deep-проверка (validate_restorability) читает копию целиком и потому дорога —
-- это главный operational cost системы (§10.7). Чтобы гонять её выборочно,
-- нужно знать, когда точку проверяли в прошлый раз.
--
-- Shallow (check_integrity) дёшева и ходит чаще: наличие и размер.
-- Разные колонки, потому что это разные вопросы: «файл на месте» и
-- «из него можно восстановиться» (инв. 21).

ALTER TABLE R_RecoveryPoints ADD COLUMN last_deep_verify_at    TIMESTAMP;
ALTER TABLE R_RecoveryPoints ADD COLUMN last_integrity_check_at TIMESTAMP;

CREATE INDEX IDX_Points_VerifyDue
    ON R_RecoveryPoints(artifact_state, meta_yml_written, last_deep_verify_at);
