package pgpb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"hash/fnv"
	"log/slog"
)

// WithAdvisoryLock wraps a cron function with pg_try_advisory_lock to ensure
// only one instance executes the job at a time across multiple PocketBase instances.
//
// The lock is held only while the function runs. If another instance already
// holds it, the function is silently skipped. It does not stop a second run in
// the same tick when an instance with a skewed clock starts after the first
// has finished.
func WithAdvisoryLock(db *sql.DB, jobID string, fn func()) func() {
	lockKey := hashJobID(jobID)

	return func() {
		unlock, acquired, err := trySessionLock(db, lockKey)
		if err != nil {
			slog.Warn("pgpb: failed to acquire advisory lock",
				slog.String("jobID", jobID),
				slog.String("error", err.Error()),
			)
			return
		}
		if !acquired {
			return
		}
		defer unlock()

		fn()
	}
}

// trySessionLock takes a session advisory lock on one dedicated connection and
// returns a function that releases it on that same connection. A session lock
// belongs to the connection that took it, so locking and unlocking through a
// pooled *sql.DB can run on two different connections and leave the lock held.
func trySessionLock(db *sql.DB, lockKey int64) (unlock func(), acquired bool, err error) {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, false, err
	}

	if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", lockKey).Scan(&acquired); err != nil {
		_ = conn.Close()
		return nil, false, err
	}
	if !acquired {
		_ = conn.Close()
		return nil, false, nil
	}

	return func() {
		if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", lockKey); err != nil {
			slog.Warn("pgpb: failed to release advisory lock",
				slog.Int64("lockKey", lockKey),
				slog.String("error", err.Error()),
			)
			// Drop the connection so the server frees the lock with the session.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		_ = conn.Close()
	}, true, nil
}

// hashJobID produces a deterministic int64 from a job ID string,
// suitable for use as a PostgreSQL advisory lock key.
func hashJobID(jobID string) int64 {
	h := fnv.New64a()
	h.Write([]byte(jobID))
	return int64(h.Sum64())
}
