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

// The zero salt preserves the lock keys of existing installations.
func schemaLockID(app App, key int64) int64 {
	salt, _ := app.Store().Get("pgpb_schema_lock_salt").(int64)
	return key ^ salt
}

// lockMigrations takes a transaction-level advisory lock as the first
// statement of the migrations data transaction. A second instance starting
// at the same time waits here until the first one commits, then sees the
// applied rows (READ COMMITTED) and skips them instead of running them again.
func lockMigrations(txApp App) error {
	_, err := txApp.DB().NewQuery("SELECT pg_advisory_xact_lock({:id})").Bind(dbx.Params{"id": schemaLockID(txApp, migrationsLockID)}).Execute()
	return err
}

// When the runner opens the data transaction, it commits before the
// auxiliary transaction. Take the auxiliary key first so other runners
// using that key wait until the auxiliary changes are visible.
func lockAuxMigrations(txApp App) error {
	// RunInTransaction reuses an existing data transaction. It may already
	// hold the data key from an earlier run, so asking for the auxiliary
	// key here could deadlock with a runner waiting for the data key.
	if _, ok := txApp.NonconcurrentDB().(*dbx.Tx); ok {
		return nil
	}

	_, err := txApp.AuxDB().NewQuery("SELECT pg_advisory_xact_lock({:id})").Bind(dbx.Params{"id": schemaLockID(txApp, migrationsAuxLockID)}).Execute()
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
