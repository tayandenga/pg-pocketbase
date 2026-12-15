package pgpb

import (
	"errors"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
)

// runContendedMigration lets the caller start a second instance's migrations
// at a specific point and wait until it queues behind the caller's lock.
func runContendedMigration(t *testing.T, sameDB bool, run func(app core.App, startOther func() error) error) {
	t.Helper()
	pgURL := getTestPostgresURL(t)
	suffix := randomSuffix()
	dataDB, auxDB := "pgpb_nested_"+suffix, "pgpb_nested_aux_"+suffix
	t.Cleanup(func() { dropTestDB(t, pgURL, dataDB) })
	if sameDB {
		auxDB = dataDB
	} else {
		t.Cleanup(func() { dropTestDB(t, pgURL, auxDB) })
	}

	newApp := func(timeout string) *pocketbase.PocketBase {
		app := NewWithPostgres(withQueryParam(t, pgURL, "lock_timeout", timeout),
			WithDataDBName(dataDB), WithAuxDBName(auxDB),
			WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir()}))
		t.Cleanup(func() { shutdownTestApp(app) })
		if err := app.Bootstrap(); err != nil {
			t.Fatal(err)
		}
		return app
	}
	// A cycle across two pools need not be visible to PostgreSQL's deadlock
	// detector. Bound both waits and let the caller time out first.
	caller, other := newApp("3s"), newApp("10s")
	var done chan error
	err := run(caller, func() error {
		done = make(chan error, 1)
		go func() { done <- other.RunSystemMigrations() }()
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
			var waiting bool
			err := caller.DB().NewQuery(`
				SELECT EXISTS (
					SELECT 1 FROM pg_locks l JOIN pg_database d ON d.oid = l.database
					WHERE l.locktype = 'advisory' AND NOT l.granted
					  AND d.datname IN ({:data}, {:aux})
				)`).Bind(map[string]any{"data": dataDB, "aux": auxDB}).Row(&waiting)
			if err != nil || waiting {
				return err
			}
			time.Sleep(10 * time.Millisecond)
		}
		return errors.New("second instance did not wait for the caller's advisory lock")
	})
	if done == nil {
		t.Fatalf("caller ended before starting the second instance: %v", err)
	}
	if otherErr := <-done; err != nil || otherErr != nil {
		t.Fatalf("caller: %v, second instance: %v", err, otherErr)
	}

	var rows int
	if err := caller.DB().NewQuery(`SELECT count(*) FROM _migrations WHERE file = '1640988000_aux_init.go'`).Row(&rows); err != nil {
		t.Fatal(err)
	}
	if logs := caller.AuxHasTable("_logs"); rows != 1 || !logs {
		t.Fatalf("expected one aux_init record and the _logs table, got %d records and _logs=%v", rows, logs)
	}
}

// revertAuxInit removes _logs and its history row after bootstrap. Keep the
// real migration, including its ReapplyCondition, for the next Up.
func revertAuxInit(app core.App) (core.MigrationsList, error) {
	var list core.MigrationsList
	for _, m := range core.SystemMigrations.Items() {
		if m.File == "1640988000_aux_init.go" {
			list.Add(m)
			break
		}
	}
	reverted, err := core.NewMigrationsRunner(app, list).Down(1)
	if err == nil && len(reverted) != 1 {
		err = errors.New("expected to revert aux_init")
	}
	return list, err
}

func TestMigrations_CallerDataTransaction(t *testing.T) {
	for _, sameDB := range []bool{false, true} {
		name := "separate"
		if sameDB {
			name = "shared"
		}
		t.Run(name, func(t *testing.T) {
			runContendedMigration(t, sameDB, func(app core.App, startOther func() error) error {
				return app.RunInTransaction(func(tx core.App) error {
					if err := tx.RunSystemMigrations(); err != nil {
						return err
					}
					// The other instance holds the auxiliary key and wants our
					// data key. Asking for its key would deadlock.
					if err := startOther(); err != nil {
						return err
					}
					return tx.RunAppMigrations()
				})
			})
		})
	}
}

func TestMigrations_CallerAuxTransaction(t *testing.T) {
	runContendedMigration(t, false, func(app core.App, startOther func() error) error {
		if _, err := revertAuxInit(app); err != nil {
			return err
		}
		return app.AuxRunInTransaction(func(tx core.App) error {
			if err := tx.RunSystemMigrations(); err != nil {
				return err
			}
			// The history row is committed but _logs is still invisible.
			if err := startOther(); err != nil {
				return err
			}
			return tx.RunAppMigrations()
		})
	})
}

func TestMigrations_CallerDataTransactionEmptyAux(t *testing.T) {
	runContendedMigration(t, false, func(app core.App, startOther func() error) error {
		list, err := revertAuxInit(app)
		if err != nil {
			return err
		}
		// Start the other runner while the caller holds the data key but
		// before either instance has created _logs.
		list.Register(func(core.App) error {
			return startOther()
		}, nil, "1600000000_start_other.go")
		return app.RunInTransaction(func(tx core.App) error {
			_, err := core.NewMigrationsRunner(tx, list).Up()
			return err
		})
	})
}

func TestMigrationsDown_HoldsTheLockUntilTheAuxCommit(t *testing.T) {
	runContendedMigration(t, false, func(app core.App, startOther func() error) error {
		return app.AuxRunInTransaction(func(tx core.App) error {
			if _, err := revertAuxInit(tx); err != nil {
				return err
			}
			// Down has released the data key. The other runner must still
			// wait for the auxiliary commit before recreating _logs.
			return startOther()
		})
	})
}
