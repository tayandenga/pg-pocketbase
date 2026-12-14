package pgpb

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
)

// TestMigrateDown_TakesTheMigrationsLock runs the same "migrate down" from
// two instances at once: the migration must be reverted once.
func TestMigrateDown_TakesTheMigrationsLock(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	suffix := randomSuffix()
	dataDB, auxDB := "pgpb_down_"+suffix, "pgpb_down_aux_"+suffix
	defer func() {
		dropTestDB(t, pgURL, dataDB)
		dropTestDB(t, pgURL, auxDB)
	}()

	newApp := func() *pocketbase.PocketBase {
		app := NewWithPostgres(pgURL,
			WithDataDBName(dataDB), WithAuxDBName(auxDB),
			WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir()}))
		if err := app.Bootstrap(); err != nil {
			t.Fatalf("bootstrap: %v", err)
		}
		return app
	}
	a, b := newApp(), newApp()
	defer shutdownTestApp(a)
	defer shutdownTestApp(b)

	var downs atomic.Int32
	list := core.MigrationsList{}
	list.Register(
		func(txApp core.App) error { return nil },
		func(txApp core.App) error {
			downs.Add(1)
			time.Sleep(300 * time.Millisecond)
			return nil
		},
		"9999999999_l0b_down_lock.go",
	)
	if _, err := core.NewMigrationsRunner(a, list).Up(); err != nil {
		t.Fatalf("up: %v", err)
	}

	var wg sync.WaitGroup
	reverted := make([][]string, 2)
	errs := make([]error, 2)
	for i, app := range []*pocketbase.PocketBase{a, b} {
		wg.Go(func() { reverted[i], errs[i] = core.NewMigrationsRunner(app, list).Down(1) })
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("down %d: %v", i, err)
		}
	}
	if n := downs.Load(); n != 1 {
		t.Fatalf("the migration was reverted %d times (reverted: %v, %v)", n, reverted[0], reverted[1])
	}
}
