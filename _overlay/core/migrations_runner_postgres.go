//go:build postgres

package core

import (
	"strings"

	"github.com/pocketbase/dbx"
)

// migrationsAppliedColumnType is BIGINT for PostgreSQL (UnixMicro overflows int4).
const migrationsAppliedColumnType = "BIGINT"

// migrationsLockID is the advisory lock key the data transaction of a
// migrations run holds ("pgpbmigr" as int64).
const migrationsLockID int64 = 0x706770626d696772

// migrationsAuxLockID is the advisory lock key the auxiliary transaction of a
// migrations run holds ("pgpbmaux" as int64). It differs from
// migrationsLockID so that both can be held at once when the data and
// auxiliary pools point at the same database: an advisory lock is scoped to
// a database, and one key taken on two connections would wait for itself.
const migrationsAuxLockID int64 = 0x706770626d617578

// lockMigrations takes a transaction-level advisory lock as the first
// statement of the migrations data transaction. A second instance starting
// at the same time waits here until the first one commits, then sees the
// applied rows (READ COMMITTED) and skips them instead of running them again.
func lockMigrations(txApp App) error {
	_, err := txApp.DB().NewQuery("SELECT pg_advisory_xact_lock({:id})").Bind(dbx.Params{"id": migrationsLockID}).Execute()
	return err
}

// lockAuxMigrations takes a transaction-level advisory lock as the first
// statement of the migrations auxiliary transaction, which encloses the data
// transaction and commits after it. The lock is therefore held for the whole
// run: a second instance cannot start until the first one's auxiliary work
// (for example the _logs table) is committed and visible to it. Without it
// the second instance was let in between the two commits, saw
// 1640988000_aux_init recorded but not _logs, and reapplied the migration
// into a duplicate key on pg_type.
//
// Every run takes the auxiliary key first and the data key second, and
// nothing takes them in the other order, so the two locks cannot deadlock.
// Like the data lock, it waits without a time limit.
func lockAuxMigrations(txApp App) error {
	_, err := txApp.AuxDB().NewQuery("SELECT pg_advisory_xact_lock({:id})").Bind(dbx.Params{"id": migrationsAuxLockID}).Execute()
	return err
}

// createMigrationsTable creates the migrations table when it is missing. An
// existing table is left alone without any DDL, so an ordinary start takes no
// lock beyond the catalog lookup. Creation runs under the migrations lock:
// concurrent CREATE TABLE IF NOT EXISTS of the same table fails on
// PostgreSQL with a unique violation on pg_type.
func createMigrationsTable(app App, tableName string, rawQuery string) error {
	exists, err := migrationsTableExists(app, tableName)
	if err != nil || exists {
		return err
	}

	return app.RunInTransaction(func(txApp App) error {
		if err := lockMigrations(txApp); err != nil {
			return err
		}
		exists, err := migrationsTableExists(txApp, tableName)
		if err != nil || exists {
			return err
		}
		_, err = txApp.DB().NewQuery(rawQuery).Execute()
		return err
	})
}

func migrationsTableExists(app App, tableName string) (bool, error) {
	var exists bool
	err := app.DB().NewQuery("SELECT to_regclass({:name}) IS NOT NULL").
		Bind(dbx.Params{"name": `"` + strings.ReplaceAll(tableName, `"`, `""`) + `"`}).
		Row(&exists)
	return exists, err
}
