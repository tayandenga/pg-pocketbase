//go:build postgres

package core

import "github.com/pocketbase/dbx"

// backupSnapshotDB reports that no database file is produced on PostgreSQL.
//
// The PocketBase backup archive contains only the local pb_data files
// (storage, hooks, etc.). The PostgreSQL databases must be backed up with
// PostgreSQL tooling (pg_dump, PITR, managed snapshots).
func backupSnapshotDB(db dbx.Builder, destPath string) (bool, error) {
	return false, nil
}

// backupCheckpoint is a no-op on PostgreSQL (no WAL checkpoint needed).
func backupCheckpoint(app App) {}
