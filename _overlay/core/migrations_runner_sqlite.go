//go:build !postgres

package core

// migrationsAppliedColumnType is INTEGER for SQLite (8-byte integer by default).
const migrationsAppliedColumnType = "INTEGER"

// lockMigrations is a no-op on SQLite: the database file allows one writer.
func lockMigrations(txApp App) error {
	return nil
}

// lockAuxMigrations is a no-op on SQLite: the database file allows one writer.
func lockAuxMigrations(txApp App) error {
	return nil
}

// createMigrationsTable runs the CREATE TABLE IF NOT EXISTS of the migrations table.
func createMigrationsTable(app App, tableName string, rawQuery string) error {
	_, err := app.DB().NewQuery(rawQuery).Execute()
	return err
}
