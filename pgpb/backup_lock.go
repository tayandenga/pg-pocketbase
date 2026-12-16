package pgpb

import (
	"context"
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
	salt, _ := app.Store().Get("pgpb_schema_lock_salt").(int64)
	backupKey := hashJobID(backupLockID) ^ salt
	restoreKey := hashJobID(restoreLockID) ^ salt

	app.OnBackupCreate().Bind(&hook.Handler[*core.BackupEvent]{
		Id: "pgpb_backup_lock",
		Func: func(e *core.BackupEvent) error {
			ctx, unlock, err := tryAcquire(e.Context, db, backupKey)
			if err != nil {
				return err
			}
			defer unlock()
			// stop the operation when the lock is lost
			e.Context = ctx
			return e.Next()
		},
		Priority: -999, // run first
	})

	app.OnBackupRestore().Bind(&hook.Handler[*core.BackupEvent]{
		Id: "pgpb_restore_lock",
		Func: func(e *core.BackupEvent) error {
			ctx, unlock, err := tryAcquire(e.Context, db, restoreKey)
			if err != nil {
				return err
			}
			defer unlock()
			// stop the operation when the lock is lost
			e.Context = ctx
			return e.Next()
		},
		Priority: -999,
	})
}

func tryAcquire(parent context.Context, db *sql.DB, lockKey int64) (ctx context.Context, unlock func(), err error) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, unlock, acquired, err := trySessionLock(parent, db, lockKey)
	if err != nil {
		slog.Warn("pgpb: failed to acquire backup advisory lock",
			slog.String("error", err.Error()),
		)
		return nil, nil, errors.New("try again later - another backup/restore operation has already been started")
	}
	if !acquired {
		return nil, nil, errors.New("try again later - another backup/restore operation has already been started")
	}
	return ctx, unlock, nil
}
