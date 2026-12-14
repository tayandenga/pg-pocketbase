//go:build !postgres

package core

import "github.com/pocketbase/dbx"

// backupSnapshotDB writes a consistent live copy of the database to destPath
// with VACUUM INTO (upstream behavior) and reports that a file was produced.
func backupSnapshotDB(db dbx.Builder, destPath string) (bool, error) {
	_, err := db.NewQuery("VACUUM INTO {:path}").Bind(dbx.Params{"path": destPath}).Execute()
	if err != nil {
		return false, err
	}
	return true, nil
}

// backupCheckpoint transfers the WAL writes accumulated during the backup
// (errors are ignored because some drivers may not support the wal_checkpoint pragma).
func backupCheckpoint(app App) {
	_, _ = app.NonconcurrentDB().NewQuery("PRAGMA wal_checkpoint(TRUNCATE)").Execute()
	_, _ = app.AuxNonconcurrentDB().NewQuery("PRAGMA wal_checkpoint(TRUNCATE)").Execute()
}
