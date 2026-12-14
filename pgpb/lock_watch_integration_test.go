package pgpb

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
)

// terminateAdvisoryLockHolders kills every backend of dbName that holds an
// advisory lock and returns how many it killed.
func terminateAdvisoryLockHolders(t *testing.T, admin *sql.DB, dbName string) int {
	t.Helper()
	var n int
	err := admin.QueryRow(`
		SELECT count(pg_terminate_backend(l.pid)) FROM pg_locks l
		JOIN pg_database d ON d.oid = l.database
		WHERE l.locktype = 'advisory' AND l.granted AND d.datname = $1`, dbName).Scan(&n)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestAdvisoryLock_AcquireHonoursTimeout: with the lock pool exhausted, a
// locked job gives up after the acquire timeout instead of waiting forever
// for a connection.
func TestAdvisoryLock_AcquireHonoursTimeout(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	dbName := "pgpb_lock_timeout_" + randomSuffix()
	db := openTestDB(t, pgURL, dbName)
	defer func() {
		db.Close()
		dropTestDB(t, pgURL, dbName)
	}()
	db.SetMaxOpenConns(1)

	old := lockAcquireTimeout
	lockAcquireTimeout = 300 * time.Millisecond
	t.Cleanup(func() { lockAcquireTimeout = old })

	busy, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()

	ran := false
	done := make(chan struct{})
	go func() {
		defer close(done)
		WithAdvisoryLock(db, "timeout_job", func() { ran = true })()
	}()

	select {
	case <-done:
		if ran {
			t.Fatal("the job ran without the lock")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("acquiring the lock waited for a connection without a timeout")
	}
}

// TestAdvisoryLock_LostConnectionCancelsJob kills the connection holding a
// cron job's lock while the job runs: the job's context must be cancelled.
func TestAdvisoryLock_LostConnectionCancelsJob(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	dbName := "pgpb_lock_lost_" + randomSuffix()
	db := openTestDB(t, pgURL, dbName)
	defer func() {
		db.Close()
		dropTestDB(t, pgURL, dbName)
	}()

	old := lockWatchInterval
	lockWatchInterval = 100 * time.Millisecond
	t.Cleanup(func() { lockWatchInterval = old })

	admin := adminDB(t, pgURL)
	cancelled := false
	WithAdvisoryLockContext(db, "lost_job", func(ctx context.Context) {
		if n := terminateAdvisoryLockHolders(t, admin, dbName); n != 1 {
			t.Errorf("expected to kill 1 lock holder, killed %d", n)
		}
		select {
		case <-ctx.Done():
			cancelled = true
		case <-time.After(5 * time.Second):
		}
	})()

	if !cancelled {
		t.Fatal("the job kept running after its lock connection died")
	}
}

// TestBackupLock_LostLockCancelsBackup kills the connection holding the
// backup lock while a backup runs: the backup's context must be cancelled,
// because another replica may now start its own.
func TestBackupLock_LostLockCancelsBackup(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	suffix := randomSuffix()
	dataDB, auxDB := "pgpb_backup_lost_"+suffix, "pgpb_backup_lost_aux_"+suffix
	defer func() {
		dropTestDB(t, pgURL, dataDB)
		dropTestDB(t, pgURL, auxDB)
	}()

	old := lockWatchInterval
	lockWatchInterval = 100 * time.Millisecond
	t.Cleanup(func() { lockWatchInterval = old })

	app := NewWithPostgres(pgURL, WithDataDBName(dataDB), WithAuxDBName(auxDB),
		WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir()}))
	if err := app.Bootstrap(); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	serveTestApp(t, app)
	defer shutdownTestApp(app)

	admin := adminDB(t, pgURL)
	errStop := errors.New("test: stop the backup")
	cancelled := false
	app.OnBackupCreate().BindFunc(func(e *core.BackupEvent) error {
		if n := terminateAdvisoryLockHolders(t, admin, dataDB); n != 1 {
			t.Errorf("expected to kill 1 lock holder, killed %d", n)
		}
		select {
		case <-e.Context.Done():
			cancelled = true
		case <-time.After(5 * time.Second):
		}
		return errStop
	})

	if err := app.CreateBackup(context.Background(), "lost_lock.zip"); !errors.Is(err, errStop) {
		t.Fatalf("backup: %v", err)
	}
	if !cancelled {
		t.Fatal("the backup kept running after its lock connection died")
	}
}
