-- D122: which objects of a database the migration carries (JSON
-- pgpack.Selection; NULL or empty means every object).
ALTER TABLE migration_databases ADD COLUMN selection TEXT;
