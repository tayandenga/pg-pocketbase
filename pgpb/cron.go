package pgpb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"hash/fnv"
	"log/slog"
	"time"
)

// WithAdvisoryLock wraps a cron function with pg_try_advisory_lock to ensure
// only one instance executes the job at a time across multiple PocketBase instances.
//
// The lock is held only while the function runs. If another instance already
// holds it, the function is silently skipped. It does not stop a second run in
// the same tick when an instance with a skewed clock starts after the first
// has finished. A job that must stop when the lock is lost should use
// WithAdvisoryLockContext.
func WithAdvisoryLock(db *sql.DB, jobID string, fn func()) func() {
	return WithAdvisoryLockContext(db, jobID, func(context.Context) { fn() })
}

// WithAdvisoryLockContext is WithAdvisoryLock for a job that takes a
// context. The context is cancelled when the connection holding the lock
// dies (the server then releases the lock and another instance may start the
// job), so the job can stop instead of running unprotected.
func WithAdvisoryLockContext(db *sql.DB, jobID string, fn func(ctx context.Context)) func() {
	lockKey := hashJobID(jobID)

	return func() {
		ctx, unlock, acquired, err := trySessionLock(context.Background(), db, lockKey)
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

		fn(ctx)
	}
}

var (
	// lockAcquireTimeout bounds getting a connection for the lock and
	// trying the lock: a full lock pool must not hang the caller.
	lockAcquireTimeout = 10 * time.Second

	// lockWatchInterval is how often the connection holding a lock is
	// pinged; a failed ping cancels the lock's context.
	lockWatchInterval = 5 * time.Second
)

// trySessionLock takes a session advisory lock on one dedicated connection and
// returns a function that releases it on that same connection. A session lock
// belongs to the connection that took it, so locking and unlocking through a
// pooled *sql.DB can run on two different connections and leave the lock held.
//
// The returned context is derived from parent and is cancelled when the
// connection holding the lock stops answering pings, because the server has
// then released the lock.
func trySessionLock(parent context.Context, db *sql.DB, lockKey int64) (ctx context.Context, unlock func(), acquired bool, err error) {
	acquireCtx, cancelAcquire := context.WithTimeout(parent, lockAcquireTimeout)
	defer cancelAcquire()

	conn, err := db.Conn(acquireCtx)
	if err != nil {
		return nil, nil, false, err
	}

	if err := conn.QueryRowContext(acquireCtx, "SELECT pg_try_advisory_lock($1)", lockKey).Scan(&acquired); err != nil {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
		return nil, nil, false, err
	}
	if !acquired {
		_ = conn.Close()
		return nil, nil, false, nil
	}

	ctx, cancel := context.WithCancel(parent)
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go watchLockConn(ctx, conn, lockKey, lockWatchInterval, cancel, stopWatch, watchDone)

	return ctx, func() {
		close(stopWatch)
		<-watchDone
		cancel()

		releaseCtx, cancelRelease := context.WithTimeout(context.Background(), lockAcquireTimeout)
		defer cancelRelease()
		if _, err := conn.ExecContext(releaseCtx, "SELECT pg_advisory_unlock($1)", lockKey); err != nil {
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

// watchLockConn pings the connection holding a lock and cancels the lock's
// context when a ping fails.
func watchLockConn(ctx context.Context, conn *sql.Conn, lockKey int64, interval time.Duration, cancel context.CancelFunc, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		pingCtx, cancelPing := context.WithTimeout(context.Background(), interval)
		err := conn.PingContext(pingCtx)
		cancelPing()
		if err != nil {
			slog.Warn("pgpb: lost the connection holding an advisory lock; cancelling the job",
				slog.Int64("lockKey", lockKey),
				slog.String("error", err.Error()),
			)
			cancel()
			return
		}
	}
}

// hashJobID produces a deterministic int64 from a job ID string,
// suitable for use as a PostgreSQL advisory lock key.
func hashJobID(jobID string) int64 {
	h := fnv.New64a()
	h.Write([]byte(jobID))
	return int64(h.Sum64())
}
