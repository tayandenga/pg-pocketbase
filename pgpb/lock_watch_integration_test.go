package pgpb

import (
	"context"
	"database/sql"
	"testing"
	"time"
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
