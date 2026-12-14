package pgpb

import (
	"sync"
	"testing"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
)

// TestConcurrentStart bootstraps several instances against the same empty
// databases at once, as replicas do on a first deploy: database auto-create,
// function shims and system migrations all run concurrently. Then each
// instance runs the same pending migration; it must be applied exactly once.
func TestConcurrentStart(t *testing.T) {
	forEachSettingsMode(t, func(t *testing.T, key string) {
		env := settingsKeyEnv(t, key)
		pgURL := getTestPostgresURL(t)
		suffix := randomSuffix()
		dataDB := "pgpb_start_" + suffix
		auxDB := "pgpb_start_aux_" + suffix
		defer func() {
			dropTestDB(t, pgURL, dataDB)
			dropTestDB(t, pgURL, auxDB)
		}()

		const instances = 5
		apps := make([]*pocketbase.PocketBase, instances)
		for i := range apps {
			apps[i] = NewWithPostgres(pgURL, WithDataDBName(dataDB), WithAuxDBName(auxDB),
				WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir(), DefaultEncryptionEnv: env}))
		}
		defer func() {
			for _, app := range apps {
				shutdownTestApp(app)
			}
		}()

		run := func(fn func(app *pocketbase.PocketBase) error) {
			t.Helper()
			var wg sync.WaitGroup
			errs := make(chan error, instances)
			start := make(chan struct{})
			for _, app := range apps {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					errs <- fn(app)
				}()
			}
			close(start)
			wg.Wait()
			close(errs)
			for err := range errs {
				if err != nil {
					t.Fatal(err)
				}
			}
		}

		run(func(app *pocketbase.PocketBase) error { return app.Bootstrap() })

		if _, err := apps[0].DB().NewQuery(`CREATE TABLE start_counter (n INT NOT NULL)`).Execute(); err != nil {
			t.Fatalf("counter table: %v", err)
		}

		var list core.MigrationsList
		list.Register(func(txApp core.App) error {
			_, err := txApp.DB().NewQuery(`INSERT INTO start_counter (n) VALUES (1)`).Execute()
			return err
		}, nil, "1800000000_count_once.go")

		run(func(app *pocketbase.PocketBase) error {
			_, err := core.NewMigrationsRunner(app, list).Up()
			return err
		})

		var count int
		if err := apps[0].DB().NewQuery(`SELECT COUNT(*) FROM start_counter`).Row(&count); err != nil {
			t.Fatalf("count: %v", err)
		}
		if count != 1 {
			t.Fatalf("expected the migration to run once, ran %d times", count)
		}
	})
}
