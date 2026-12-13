//go:build postgres

package core

import "github.com/pocketbase/dbx"

// migrationsAppliedColumnType is BIGINT for PostgreSQL (UnixMicro overflows int4).
const migrationsAppliedColumnType = "BIGINT"

// migrationsLockID is the advisory lock key held while migrations run
// ("pgpbmigr" as int64).
const migrationsLockID int64 = 0x706770626d696772

// lockMigrations takes a transaction-level advisory lock as the first
// statement of the migrations transaction. A second instance starting at
// the same time waits here until the first one commits, then sees the
// applied rows (READ COMMITTED) and skips them instead of running them again.
func lockMigrations(txApp App) error {
	_, err := txApp.DB().NewQuery("SELECT pg_advisory_xact_lock({:id})").Bind(dbx.Params{"id": migrationsLockID}).Execute()
	return err
}

// createMigrationsTable runs the CREATE TABLE IF NOT EXISTS of the migrations
// table under the migrations lock: concurrent CREATE TABLE IF NOT EXISTS of
// the same table fails on PostgreSQL with a unique violation on pg_type.
func createMigrationsTable(app App, rawQuery string) error {
	return app.RunInTransaction(func(txApp App) error {
		if err := lockMigrations(txApp); err != nil {
			return err
		}
		_, err := txApp.DB().NewQuery(rawQuery).Execute()
		return err
	})
}
