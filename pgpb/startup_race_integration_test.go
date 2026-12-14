package pgpb

import (
	"sync"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
)

// TestColdStart_SettingsInsertDoesNotCollide starts two instances at once
// against empty databases. Both find no settings row; the insert of one must
// not fail the start of the other on the primary key.
func TestColdStart_SettingsInsertDoesNotCollide(t *testing.T) {
	forEachSettingsMode(t, func(t *testing.T, key string) {
		env := settingsKeyEnv(t, key)
		pgURL := getTestPostgresURL(t)
		suffix := randomSuffix()
		dataDB, auxDB := "pgpb_coldset_"+suffix, "pgpb_coldset_aux_"+suffix
		defer func() {
			dropTestDB(t, pgURL, dataDB)
			dropTestDB(t, pgURL, auxDB)
		}()
		// create both databases (and the shims) first, so the two starts race
		// on the settings row and not on CREATE DATABASE
		for _, name := range []string{dataDB, auxDB} {
			if err := BootstrapFunctions(pgURL, name); err != nil {
				t.Fatal(err)
			}
		}

		apps := make([]*pocketbase.PocketBase, 2)
		for i := range apps {
			apps[i] = NewWithPostgres(pgURL,
				WithDataDBName(dataDB), WithAuxDBName(auxDB),
				WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir(), DefaultEncryptionEnv: env}))
			// widen the window between "no row" and the insert
			apps[i].OnModelCreate("_params").BindFunc(func(e *core.ModelEvent) error {
				time.Sleep(300 * time.Millisecond)
				return e.Next()
			})
		}

		var wg sync.WaitGroup
		errs := make([]error, len(apps))
		for i, app := range apps {
			wg.Go(func() { errs[i] = app.Bootstrap() })
		}
		wg.Wait()
		for i, app := range apps {
			defer shutdownTestApp(app)
			if errs[i] != nil {
				t.Fatalf("start %d: %v", i, errs[i])
			}
		}
		for i, app := range apps {
			if app.Settings().Meta.AppName == "" {
				t.Fatalf("instance %d has no settings loaded", i)
			}
		}
	})
}
