package pgpb

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
)

// TestBridge_ReloadsAfterListenReconnect kills the LISTEN connections of
// one instance, changes a collection and a setting on another instance while
// they are down, and expects the first instance to converge once it listens
// again, without a restart.
func TestBridge_ReloadsAfterListenReconnect(t *testing.T) {
	forEachSettingsMode(t, func(t *testing.T, key string) {
		env := settingsKeyEnv(t, key)
		pgURL := getTestPostgresURL(t)
		suffix := randomSuffix()
		dataDB := "pgpb_relisten_" + suffix
		auxDB := "pgpb_relisten_aux_" + suffix
		defer func() {
			dropTestDB(t, pgURL, dataDB)
			dropTestDB(t, pgURL, auxDB)
		}()

		newApp := func(appName string) *pocketbase.PocketBase {
			app := NewWithPostgres(withQueryParam(t, pgURL, "application_name", appName),
				WithDataDBName(dataDB), WithAuxDBName(auxDB), WithBridge(),
				// a long reconnect delay keeps the gap open while the test writes
				withListenTiming(3*time.Second, 0),
				WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir(), DefaultEncryptionEnv: env}))
			if err := app.Bootstrap(); err != nil {
				t.Fatalf("bootstrap %s: %v", appName, err)
			}
			serveTestApp(t, app)
			return app
		}

		a := newApp("pgpb_relisten_a_" + suffix)
		defer shutdownTestApp(a)
		b := newApp("pgpb_relisten_b_" + suffix)
		defer shutdownTestApp(b)

		// b's settings are read where they are loaded: upstream readers
		// (Clone, MarshalJSON) race with a concurrent reload
		var bAppName atomic.Value
		bAppName.Store("")
		b.OnSettingsReload().BindFunc(func(e *core.SettingsReloadEvent) error {
			err := e.Next()
			bAppName.Store(e.App.Settings().Meta.AppName)
			return err
		})

		admin := adminDB(t, pgURL)
		var killed int
		if err := admin.QueryRow(`
			SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity
			WHERE application_name = $1 AND query LIKE 'LISTEN %'`, "pgpb_relisten_b_"+suffix).Scan(&killed); err != nil {
			t.Fatal(err)
		}
		if killed != bridgeListenConns {
			t.Fatalf("expected to kill %d LISTEN connections, killed %d", bridgeListenConns, killed)
		}

		// changes made while b does not listen
		col := core.NewBaseCollection("relisten_" + suffix)
		if err := a.Save(col); err != nil {
			t.Fatalf("create collection: %v", err)
		}
		settings, err := a.Settings().Clone()
		if err != nil {
			t.Fatal(err)
		}
		settings.Meta.AppName = "relisten-" + suffix
		if err := a.Save(settings); err != nil {
			t.Fatalf("save settings: %v", err)
		}

		if _, err := b.FindCachedCollectionByNameOrId(col.Name); err == nil {
			t.Fatal("b saw the collection while its listeners were down; the gap was not real")
		}

		deadline := time.Now().Add(15 * time.Second)
		for {
			_, colErr := b.FindCachedCollectionByNameOrId(col.Name)
			appName := bAppName.Load().(string)
			if colErr == nil && appName == "relisten-"+suffix {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("b did not converge: collection err %v, app name %q", colErr, appName)
			}
			time.Sleep(100 * time.Millisecond)
		}
	})
}

// TestBridge_ListenPingKeepsQuietConnection: a silent LISTEN connection is
// pinged and kept, not dropped and re-established.
func TestBridge_ListenPingKeepsQuietConnection(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	dbName := "pgpb_listen_ping_" + randomSuffix()
	db := openTestDB(t, pgURL, dbName)
	defer func() {
		db.Close()
		dropTestDB(t, pgURL, dbName)
	}()

	u := mustParseConnURL(pgURL)
	u.Path = "/" + dbName
	bridge := &RealtimeBridge{channelID: genChannelID(), db: db, connURL: u.String(), pingInterval: 100 * time.Millisecond}

	ctx, cancel := contextWithTimeout(5 * time.Second)
	defer cancel()

	relistens := make(chan string, 10)
	bridge.onRelisten = func(ch string) { relistens <- ch }
	got := make(chan string, 10)
	ready := make(chan struct{})
	go bridge.listenLoop(ctx, "ping_test", func() { close(ready) }, func(n *pgconnNotification) { got <- n.Payload })
	<-ready

	// several ping intervals pass in silence; the connection must stay up
	time.Sleep(500 * time.Millisecond)
	select {
	case ch := <-relistens:
		t.Fatalf("quiet connection was dropped and re-established (%s)", ch)
	default:
	}
	if _, err := db.Exec(`SELECT pg_notify('ping_test', 'after-pings')`); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-got:
		if p != "after-pings" {
			t.Fatalf("payload %q", p)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no notification after pings")
	}
}

// TestBridge_TerminateWaitsForReconnectReload kills the LISTEN connections
// and terminates the app while the reload that follows the reconnect is
// running: terminate must return only after the reload finished, or the
// teardown that follows (ClearBootstrap) pulls the app from under it.
func TestBridge_TerminateWaitsForReconnectReload(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	suffix := randomSuffix()
	dataDB := "pgpb_termwait_" + suffix
	auxDB := "pgpb_termwait_aux_" + suffix
	appName := "pgpb_termwait_" + suffix
	defer func() {
		dropTestDB(t, pgURL, dataDB)
		dropTestDB(t, pgURL, auxDB)
	}()

	app := NewWithPostgres(withQueryParam(t, pgURL, "application_name", appName),
		WithDataDBName(dataDB), WithAuxDBName(auxDB), WithBridge(),
		withListenTiming(50*time.Millisecond, 0),
		WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir()}))
	if err := app.Bootstrap(); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	serveTestApp(t, app)

	started := make(chan struct{}, 10)
	var finished atomic.Bool
	app.OnSettingsReload().BindFunc(func(e *core.SettingsReloadEvent) error {
		started <- struct{}{}
		time.Sleep(500 * time.Millisecond)
		err := e.Next()
		finished.Store(true)
		return err
	})

	admin := adminDB(t, pgURL)
	if _, err := admin.Exec(`
		SELECT pg_terminate_backend(pid) FROM pg_stat_activity
		WHERE application_name = $1 AND query LIKE 'LISTEN %'`, appName); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("no reload after the reconnect")
	}

	_ = app.OnTerminate().Trigger(&core.TerminateEvent{App: app})
	if !finished.Load() {
		t.Fatal("terminate returned while a bridge reload was still running")
	}
	_ = app.ClearBootstrap()
}
