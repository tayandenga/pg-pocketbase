package pgpb

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"
)

// TestAdvisoryLock_NoLeakOnPooledDB calls the locked wrappers concurrently on
// one pooled *sql.DB. A session advisory lock taken on one pool connection and
// released on another stays held for the life of the first connection, after
// which no other instance can take it.
func TestAdvisoryLock_NoLeakOnPooledDB(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	dbName := "pgpb_test_lock_pool_" + randomSuffix()
	db := openTestDB(t, pgURL, dbName)
	other := openTestDB(t, pgURL, dbName)
	defer func() {
		db.Close()
		other.Close()
		dropTestDB(t, pgURL, dbName)
	}()
	db.SetMaxOpenConns(10)

	cron := WithAdvisoryLock(db, "pool_job", func() { time.Sleep(time.Millisecond) })
	backupKey := hashJobID("pool_backup")

	var wg sync.WaitGroup
	for i := 0; i < 400; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); cron() }()
		go func() {
			defer wg.Done()
			_, unlock, err := tryAcquire(context.Background(), db, backupKey)
			if err != nil {
				return // held by a concurrent call
			}
			time.Sleep(time.Millisecond)
			unlock()
		}()
	}
	wg.Wait()

	var held int
	if err := other.QueryRow(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&held); err != nil {
		t.Fatal(err)
	}
	if held != 0 {
		t.Fatalf("expected no advisory locks after all calls returned, %d still held", held)
	}

	ran := false
	WithAdvisoryLock(other, "pool_job", func() { ran = true })()
	if !ran {
		t.Fatal("another instance could not take the job lock afterwards")
	}
}

// TestAdvisoryLock_UnlocksOnLockingConnection makes the job itself take the
// pool's idle connection, which is the one the lock was taken on when locking
// goes through the pool. The unlock must still reach that connection.
func TestAdvisoryLock_UnlocksOnLockingConnection(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	dbName := "pgpb_test_lock_conn_" + randomSuffix()
	db := openTestDB(t, pgURL, dbName)
	other := openTestDB(t, pgURL, dbName)
	defer func() {
		db.Close()
		other.Close()
		dropTestDB(t, pgURL, dbName)
	}()
	db.SetMaxOpenConns(3)
	db.SetMaxIdleConns(3)

	// takeIdleConn checks out the pool's idle connection and keeps it until
	// the test returns it, so a later pooled query must use another one.
	takeIdleConn := func(t *testing.T) *sql.Conn {
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatalf("could not take a connection: %v", err)
		}
		return conn
	}

	assertNoAdvisoryLocks := func(t *testing.T) {
		t.Helper()
		var held int
		if err := other.QueryRow(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&held); err != nil {
			t.Fatal(err)
		}
		if held != 0 {
			t.Fatalf("%d advisory lock(s) still held after the call returned", held)
		}
	}

	t.Run("cron", func(t *testing.T) {
		var held *sql.Conn
		WithAdvisoryLock(db, "conn_job", func() { held = takeIdleConn(t) })()
		if held == nil {
			t.Fatal("job did not run")
		}
		defer held.Close()
		assertNoAdvisoryLocks(t)
	})

	t.Run("backup", func(t *testing.T) {
		_, unlock, err := tryAcquire(context.Background(), db, hashJobID("conn_backup"))
		if err != nil {
			t.Fatal(err)
		}
		held := takeIdleConn(t)
		defer held.Close()
		unlock()
		assertNoAdvisoryLocks(t)
	})
}
