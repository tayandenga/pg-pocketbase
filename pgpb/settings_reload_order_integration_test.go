package pgpb

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
)

// TestReloadSettings_ReadsUnderTheReloadLock: a reload that waits for
// another one must read the stored settings after it gets its turn, not
// before. Otherwise it installs the value it read while waiting and a newer
// stored value is lost until the next settings change.
func TestReloadSettings_ReadsUnderTheReloadLock(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	suffix := randomSuffix()
	dataDB, auxDB := "pgpb_reloadorder_"+suffix, "pgpb_reloadorder_aux_"+suffix

	app := NewWithPostgres(pgURL, WithDataDBName(dataDB), WithAuxDBName(auxDB),
		WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir()}))
	if err := app.Bootstrap(); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	defer func() {
		shutdownTestApp(app)
		dropTestDB(t, pgURL, dataDB)
		dropTestDB(t, pgURL, auxDB)
	}()

	var armed atomic.Bool
	entered := make(chan struct{})
	release := make(chan struct{})
	app.OnSettingsReload().BindFunc(func(e *core.SettingsReloadEvent) error {
		if armed.CompareAndSwap(true, false) {
			close(entered)
			<-release
		}
		return e.Next()
	})

	storeAppName := func(name string) {
		t.Helper()
		_, err := app.DB().NewQuery(
			`UPDATE {{_params}} SET [[value]] = jsonb_set([[value]]::jsonb, '{meta,appName}', to_jsonb({:name}::text)) WHERE [[id]] = 'settings'`,
		).Bind(dbx.Params{"name": name}).Execute()
		if err != nil {
			t.Fatalf("store %s: %v", name, err)
		}
	}

	var wg sync.WaitGroup
	reload := func() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := app.ReloadSettings(); err != nil {
				t.Errorf("reload: %v", err)
			}
		}()
	}

	// the first reload holds the reload lock inside its hook
	armed.Store(true)
	reload()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("first reload never reached its hook")
	}

	// the second reload starts while the first holds the lock; its stored
	// value changes again before it gets the lock
	storeAppName("second")
	reload()
	time.Sleep(300 * time.Millisecond)
	storeAppName("third")

	close(release)
	wg.Wait()

	if got := app.Settings().Meta.AppName; got != "third" {
		t.Fatalf("app name %q after both reloads, want the stored %q", got, "third")
	}
}
