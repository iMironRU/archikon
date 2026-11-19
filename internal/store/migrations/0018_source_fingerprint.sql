-- Отпечаток файловой базы (v1.42): по нему видно, что «новая» база — это
-- переехавшая старая. Размер сюда не входит: он меняется каждый день.
ALTER TABLE R_Sources ADD COLUMN config_format TEXT;
ALTER TABLE R_Sources ADD COLUMN config_tables INTEGER;
