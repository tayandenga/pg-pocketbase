package pgpb

import (
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/security"
)

// TestReloadSettings_ReadsUnderTheReloadLock: a reload that waits for
// another one must read the stored settings after it gets its turn, not
// before. Otherwise it installs the value it read while waiting and a newer
// stored value is lost until the next settings change.
func TestReloadSettings_ReadsUnderTheReloadLock(t *testing.T) {
	forEachSettingsMode(t, func(t *testing.T, key string) {
		env := settingsKeyEnv(t, key)
		pgURL := getTestPostgresURL(t)
		suffix := randomSuffix()
		dataDB, auxDB := "pgpb_reloadorder_"+suffix, "pgpb_reloadorder_aux_"+suffix

		app := NewWithPostgres(pgURL, WithDataDBName(dataDB), WithAuxDBName(auxDB),
			WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir(), DefaultEncryptionEnv: env}))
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

		// writes the stored settings directly, in the form the mode uses
		storeAppName := func(name string) {
			t.Helper()
			if err := storeSettingsAppName(app, key, name); err != nil {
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
	})
}

// TestReloadSettings_TransactionAppSharesTheReloadLock: a transaction runs
// on a copy of the app that shares its settings. A reload through that copy
// and a reload through the app write the same settings, so they must not
// run at the same time.
func TestReloadSettings_TransactionAppSharesTheReloadLock(t *testing.T) {
	forEachSettingsMode(t, func(t *testing.T, key string) {
		env := settingsKeyEnv(t, key)
		pgURL := getTestPostgresURL(t)
		suffix := randomSuffix()
		dataDB, auxDB := "pgpb_reloadtx_"+suffix, "pgpb_reloadtx_aux_"+suffix

		app := NewWithPostgres(pgURL, WithDataDBName(dataDB), WithAuxDBName(auxDB),
			WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir(), DefaultEncryptionEnv: env}))
		if err := app.Bootstrap(); err != nil {
			t.Fatalf("bootstrap: %v", err)
		}
		defer func() {
			shutdownTestApp(app)
			dropTestDB(t, pgURL, dataDB)
			dropTestDB(t, pgURL, auxDB)
		}()

		var armed atomic.Bool
		var inside, overlaps atomic.Int32
		entered := make(chan struct{})
		release := make(chan struct{})
		app.OnSettingsReload().BindFunc(func(e *core.SettingsReloadEvent) error {
			if inside.Add(1) > 1 {
				overlaps.Add(1)
			}
			defer inside.Add(-1)
			if armed.CompareAndSwap(true, false) {
				close(entered)
				<-release
			}
			return e.Next()
		})

		var wg sync.WaitGroup
		wg.Add(2)

		// the reload through the transaction's app holds the lock in its hook
		armed.Store(true)
		go func() {
			defer wg.Done()
			err := app.RunInTransaction(func(txApp core.App) error {
				return txApp.ReloadSettings()
			})
			if err != nil {
				t.Errorf("reload in transaction: %v", err)
			}
		}()
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the transaction's reload never reached its hook")
		}

		go func() {
			defer wg.Done()
			if err := app.ReloadSettings(); err != nil {
				t.Errorf("reload: %v", err)
			}
		}()
		time.Sleep(300 * time.Millisecond)

		close(release)
		wg.Wait()

		if n := overlaps.Load(); n != 0 {
			t.Fatalf("the app's reload ran while the transaction's reload was running (%d overlap)", n)
		}
	})
}

// TestReloadSettings_SaveInTransactionWhileAReloadRuns: settings saved in a
// transaction reload after the commit and wait for a reload that is running
// on another goroutine; nothing waits on itself.
func TestReloadSettings_SaveInTransactionWhileAReloadRuns(t *testing.T) {
	forEachSettingsMode(t, func(t *testing.T, key string) {
		env := settingsKeyEnv(t, key)
		pgURL := getTestPostgresURL(t)
		suffix := randomSuffix()
		dataDB, auxDB := "pgpb_reloadsave_"+suffix, "pgpb_reloadsave_aux_"+suffix

		app := NewWithPostgres(pgURL, WithDataDBName(dataDB), WithAuxDBName(auxDB),
			WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir(), DefaultEncryptionEnv: env}))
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

		armed.Store(true)
		reloadDone := make(chan error, 1)
		go func() { reloadDone <- app.ReloadSettings() }()
		<-entered

		saveDone := make(chan error, 1)
		go func() {
			saveDone <- app.RunInTransaction(func(txApp core.App) error {
				s := txApp.Settings()
				s.Meta.AppName = "saved-in-tx"
				return txApp.Save(s)
			})
		}()
		time.Sleep(300 * time.Millisecond)
		close(release)

		for name, ch := range map[string]chan error{"reload": reloadDone, "save": saveDone} {
			select {
			case err := <-ch:
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s did not finish", name)
			}
		}
		if got := app.Settings().Meta.AppName; got != "saved-in-tx" {
			t.Fatalf("app name %q, want %q", got, "saved-in-tx")
		}
	})
}

// storeSettingsAppName changes meta.appName in the stored settings row with
// plain SQL, bypassing PocketBase. With key set the row holds
// security.Encrypt output, so the value is decrypted, edited and encrypted
// again.
func storeSettingsAppName(app core.App, key, name string) error {
	if key == "" {
		_, err := app.DB().NewQuery(
			`UPDATE {{_params}} SET [[value]] = jsonb_set([[value]]::jsonb, '{meta,appName}', to_jsonb({:name}::text)) WHERE [[id]] = 'settings'`,
		).Bind(dbx.Params{"name": name}).Execute()
		return err
	}

	var stored string
	if err := app.DB().NewQuery(`SELECT [[value]] FROM {{_params}} WHERE [[id]] = 'settings'`).Row(&stored); err != nil {
		return err
	}
	plain, err := security.Decrypt(stored, key)
	if err != nil {
		return err
	}
	var doc map[string]any
	if err := json.Unmarshal(plain, &doc); err != nil {
		return err
	}
	meta, _ := doc["meta"].(map[string]any)
	if meta == nil {
		return fmt.Errorf("stored settings have no meta")
	}
	meta["appName"] = name
	plain, err = json.Marshal(doc)
	if err != nil {
		return err
	}
	encrypted, err := security.Encrypt(plain, key)
	if err != nil {
		return err
	}
	_, err = app.DB().NewQuery(`UPDATE {{_params}} SET [[value]] = {:v} WHERE [[id]] = 'settings'`).
		Bind(dbx.Params{"v": encrypted}).Execute()
	return err
}
