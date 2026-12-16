package pgpb

import (
	"database/sql"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/subscriptions"
)

func TestSchemaOptions(t *testing.T) {
	raw := withQueryParam(t, getTestPostgresURL(t), "search_path", "previous")
	t.Setenv("PGPB_SCHEMA", "")
	if got, err := defaultPgConfig().schemaURL(raw); err != nil || got != raw {
		t.Fatalf("changed default URL: %v", err)
	}
	for _, name := range []string{"", "a\x00b", strings.Repeat("ö", 32), "\xff"} {
		cfg := defaultPgConfig()
		WithSchema(name)(&cfg)
		if _, err := cfg.schemaURL(raw); err == nil {
			t.Errorf("accepted schema %q", name)
		}
	}
	t.Setenv("PGPB_SCHEMA", `Case,"Test`)
	got, err := defaultPgConfig().schemaURL(raw)
	if err != nil || mustParseConnURL(got).Query().Get("search_path") != `"Case,""Test"` {
		t.Fatalf("invalid quoted path: %v", err)
	}
}

func TestSchemaIsolation(t *testing.T) {
	name := "pgpb_shared_" + randomSuffix()
	u := restrictedDatabases(t, name)
	db := closingTestDB(t, u.String(), name)
	if _, err := db.Exec(`CREATE EXTENSION pgcrypto WITH SCHEMA public;
		CREATE SCHEMA app_one; CREATE SCHEMA app_two;
		CREATE TABLE public._logs (marker text)`); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PGPB_SCHEMA", "app_two")
	start := func(schema string, options ...Option) *pocketbase.PocketBase {
		t.Helper()
		opts := []Option{WithDataDBName(name), WithAuxDBName(name), WithBridge(),
			WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir()})}
		app := NewWithPostgres(withQueryParam(t, u.String(), "lock_timeout", "2s"), append(opts, options...)...)
		t.Cleanup(func() { shutdownTestApp(app) })
		if err := app.Bootstrap(); err != nil {
			t.Fatal(err)
		}
		serveTestApp(t, app)
		for _, pool := range []string{"bridge", "backupLock", "tempKV", "adminElevation"} {
			v, _ := app.Store().Get(sidePoolsStoreKey).(*sync.Map).Load(pool)
			var path string
			if err := v.(*sql.DB).QueryRow("SELECT current_schema()").Scan(&path); err != nil || path != schema {
				t.Fatalf("%s uses %q: %v", pool, path, err)
			}
		}
		var current string
		if err := app.AuxDB().NewQuery("SELECT current_schema() WHERE length(randomblob(5))=5").Row(&current); err != nil || current != schema {
			t.Fatalf("auxiliary uses %q: %v", current, err)
		}
		return app
	}
	a := start("app_one", WithSchema("app_one"))
	replica := start("app_one", WithSchema("app_one"))
	b := start("app_two")
	// The owner may also bootstrap a missing schema with a quoted name.
	const quoted = `App, "Extra"`
	start(quoted, WithSchema(quoted))

	c := core.NewBaseCollection("only_here")
	if err := a.Save(c); err != nil {
		t.Fatal(err)
	}
	if _, err := b.FindCollectionByNameOrId(c.Name); err == nil || b.HasTable(c.Name) {
		t.Fatal("collection crossed schemas")
	}
	kv := a.Store().Get("pgpb_tempkv").(*TempKV)
	if err := kv.Set("key", "value", time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.Store().Get("pgpb_tempkv").(*TempKV).Get("key"); ok {
		t.Fatal("temporary value crossed schemas")
	}

	var local, foreign atomic.Int32
	count := func(n *atomic.Int32) func(*core.SettingsReloadEvent) error {
		return func(e *core.SettingsReloadEvent) error { n.Add(1); return e.Next() }
	}
	replica.OnSettingsReload().BindFunc(count(&local))
	b.OnSettingsReload().BindFunc(count(&foreign))
	if _, err := a.DB().NewQuery("UPDATE _params SET value=value WHERE id='settings'").Execute(); err != nil {
		t.Fatal(err)
	}
	event := &core.RealtimeConnectRequestEvent{Client: subscriptions.NewDefaultClient()}
	if err := a.OnRealtimeConnectRequest().Trigger(event); err != nil {
		t.Fatal(err)
	}
	event.Client.Subscribe("only_here/*")
	if err := event.Client.(*BridgedClient).BroadcastChanges(t.Context()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for local.Load() == 0 || replica.SubscriptionsBroker().TotalClients() == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("replica missed settings (%d) or subscriptions (%d)", local.Load(), replica.SubscriptionsBroker().TotalClients())
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Hold both migration locks across a complete run in the other schema.
	if err := a.AuxRunInTransaction(func(tx core.App) error {
		if err := tx.RunSystemMigrations(); err != nil {
			return err
		}
		return tx.RunInTransaction(func(data core.App) error {
			if err := data.RunSystemMigrations(); err != nil {
				return err
			}
			return b.RunSystemMigrations()
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.OnBackupCreate().Trigger(&core.BackupEvent{App: a}, func(*core.BackupEvent) error {
		if err := replica.OnBackupCreate().Trigger(&core.BackupEvent{App: replica}); err == nil {
			t.Error("replica bypassed lock")
		}
		return b.OnBackupCreate().Trigger(&core.BackupEvent{App: b})
	}); err != nil {
		t.Fatal(err)
	}

	var clients int
	if err := b.DB().NewQuery("SELECT count(*) FROM _realtime_clients").Row(&clients); err != nil || clients != 0 || foreign.Load() != 0 || b.SubscriptionsBroker().TotalClients() != 0 {
		t.Fatalf("bridge crossed schemas: stored=%d, reloads=%d, clients=%d: %v", clients, foreign.Load(), b.SubscriptionsBroker().TotalClients(), err)
	}
	if _, err := replica.FindCachedCollectionByNameOrId(c.Name); err != nil {
		t.Fatal(err)
	}
}
