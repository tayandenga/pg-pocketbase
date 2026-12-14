package pgpb

import (
	"database/sql"
	"errors"
	"log/slog"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"
)

const (
	backupLockID  = "pgpb_backup"
	restoreLockID = "pgpb_restore"
)

// BindBackupLock registers hooks that use PostgreSQL advisory locks to
// prevent concurrent backup/restore operations across replicas.
// Without this, each replica's local app.Store() mutex is independent,
// allowing two replicas to run backups simultaneously.
func BindBackupLock(app *pocketbase.PocketBase, db *sql.DB) {
	backupKey := hashJobID(backupLockID)
	restoreKey := hashJobID(restoreLockID)

	app.OnBackupCreate().Bind(&hook.Handler[*core.BackupEvent]{
		Id: "pgpb_backup_lock",
		Func: func(e *core.BackupEvent) error {
			unlock, err := tryAcquire(db, backupKey)
			if err != nil {
				return err
			}
			defer unlock()
			return e.Next()
		},
		Priority: -999, // run first
	})

	app.OnBackupRestore().Bind(&hook.Handler[*core.BackupEvent]{
		Id: "pgpb_restore_lock",
		Func: func(e *core.BackupEvent) error {
			unlock, err := tryAcquire(db, restoreKey)
			if err != nil {
				return err
			}
			defer unlock()
			return e.Next()
		},
		Priority: -999,
	})
}

func tryAcquire(db *sql.DB, lockKey int64) (unlock func(), err error) {
	unlock, acquired, err := trySessionLock(db, lockKey)
	if err != nil {
		slog.Warn("pgpb: failed to acquire backup advisory lock",
			slog.String("error", err.Error()),
		)
		return nil, errors.New("try again later - another backup/restore operation has already been started")
	}
	if !acquired {
		return nil, errors.New("try again later - another backup/restore operation has already been started")
	}
	return unlock, nil
}
