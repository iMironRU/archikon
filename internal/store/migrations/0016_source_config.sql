-- Конфигурация файловой базы: что за база на самом деле (v1.37).
--
-- Оператор видит «Колос» и не знает, что это «Бухгалтерия предприятия 3.0.145».
-- Читается помощником archikon-1cdinfo (отдельный процесс, LGPL-3) при скане;
-- здесь — только результат наблюдения, без влияния на идентичность источника.
ALTER TABLE R_Sources ADD COLUMN config_name    TEXT;
ALTER TABLE R_Sources ADD COLUMN config_version TEXT;
-- config_checked_at — когда конфигурацию читали: по нему видно, что поле
-- пустое не «не умеем», а «в базе этого нет».
ALTER TABLE R_Sources ADD COLUMN config_checked_at TIMESTAMP;
