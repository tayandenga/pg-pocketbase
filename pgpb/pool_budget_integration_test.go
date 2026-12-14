package pgpb

import (
	"context"
	"database/sql"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase"
)

func TestPoolSizes_CallerConfigIsNotOverwritten(t *testing.T) {
	cfg := defaultPgConfig()
	WithPocketBaseConfig(pocketbase.Config{DataMaxOpenConns: 7, DataMaxIdleConns: 2, AuxMaxOpenConns: 4})(&cfg)
	cfg.resolvePools()
	if cfg.dataMaxOpenConns != 7 || cfg.dataMaxIdleConns != 2 || cfg.auxMaxOpenConns != 4 {
		t.Fatalf("pocketbase.Config pool sizes overwritten: data %d/%d aux %d",
			cfg.dataMaxOpenConns, cfg.dataMaxIdleConns, cfg.auxMaxOpenConns)
	}
	if cfg.auxMaxIdleConns != DefaultAuxMaxIdleConns {
		t.Fatalf("unset field should keep the default, got %d", cfg.auxMaxIdleConns)
	}

	// WithPoolSizes wins over the PocketBase config, whatever the order
	cfg = defaultPgConfig()
	WithPoolSizes(PoolSizes{DataMaxOpen: 9})(&cfg)
	WithPocketBaseConfig(pocketbase.Config{DataMaxOpenConns: 7})(&cfg)
	cfg.resolvePools()
	if cfg.dataMaxOpenConns != 9 {
		t.Fatalf("WithPoolSizes should win, got %d", cfg.dataMaxOpenConns)
	}
}

func TestMaxConnections_Formula(t *testing.T) {
	if got, want := MaxConnections(), 70+20+2+3+3+1; got != want {
		t.Fatalf("default budget without bridge: got %d, want %d", got, want)
	}
	if got, want := MaxConnections(WithBridge()), 70+20+2+3+3+1+5+3; got != want {
		t.Fatalf("default budget with bridge: got %d, want %d", got, want)
	}
	small := []Option{WithBridge(), WithPoolSizes(PoolSizes{
		DataMaxOpen: 4, AuxMaxOpen: 2, Bridge: 2, BackupLock: 1, TempKV: 1, AdminElevation: 1,
	})}
	if got, want := MaxConnections(small...), 4+2+1+1+1+1+2+3; got != want {
		t.Fatalf("small budget: got %d, want %d", got, want)
	}
}

// TestPoolSizes_ReplicaStaysWithinBudget starts one bridged instance with
// small pools, drives every pool past its limit and samples
// pg_stat_activity: the instance never holds more connections than
// MaxConnections says.
func TestPoolSizes_ReplicaStaysWithinBudget(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	suffix := randomSuffix()
	dataDB := "pgpb_budget_" + suffix
	auxDB := "pgpb_budget_aux_" + suffix
	appName := "pgpb_budget_" + suffix
	defer func() {
		dropTestDB(t, pgURL, dataDB)
		dropTestDB(t, pgURL, auxDB)
	}()

	opts := []Option{
		WithDataDBName(dataDB), WithAuxDBName(auxDB), WithBridge(),
		WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir()}),
		WithPoolSizes(PoolSizes{DataMaxOpen: 4, DataMaxIdle: 2, AuxMaxOpen: 2, Bridge: 2, BackupLock: 1, TempKV: 1, AdminElevation: 1}),
	}
	budget := MaxConnections(opts...)

	admin := adminDB(t, pgURL)
	var peak atomic.Int64
	sampleCtx, stopSampling := context.WithCancel(context.Background())
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		for sampleCtx.Err() == nil {
			var n int64
			if err := admin.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE application_name = $1`, appName).Scan(&n); err == nil {
				for {
					old := peak.Load()
					if n <= old || peak.CompareAndSwap(old, n) {
						break
					}
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	app := NewWithPostgres(withQueryParam(t, pgURL, "application_name", appName), opts...)
	if err := app.Bootstrap(); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	serveTestApp(t, app)
	defer shutdownTestApp(app)

	pools := map[string]*sql.DB{}
	if m, ok := app.Store().Get(sidePoolsStoreKey).(*sync.Map); ok {
		m.Range(func(k, v any) bool { pools[k.(string)] = v.(*sql.DB); return true })
	}
	wantLimits := map[string]int{"bridge": 2, "backupLock": 1, "tempKV": 1, "adminElevation": 1}
	for name, want := range wantLimits {
		db := pools[name]
		if db == nil {
			t.Fatalf("side pool %q not registered", name)
		}
		if got := db.Stats().MaxOpenConnections; got != want {
			t.Fatalf("side pool %q: max open %d, want %d", name, got, want)
		}
	}

	// drive every pool well past its limit at once
	var wg sync.WaitGroup
	sleepers := []func() error{
		func() error { _, err := app.DB().NewQuery("SELECT pg_sleep(0.05)").Execute(); return err },
		func() error { _, err := app.AuxDB().NewQuery("SELECT pg_sleep(0.05)").Execute(); return err },
	}
	for name, db := range pools {
		sleepers = append(sleepers, func() error {
			_, err := db.Exec("SELECT pg_sleep(0.05)")
			if err != nil {
				t.Errorf("pool %s: %v", name, err)
			}
			return err
		})
	}
	errs := make(chan error, 400)
	for range 20 {
		for _, fn := range sleepers {
			wg.Add(1)
			go func() { defer wg.Done(); errs <- fn() }()
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("load query: %v", err)
		}
	}
	time.Sleep(50 * time.Millisecond)
	stopSampling()
	<-sampled

	got := peak.Load()
	t.Logf("peak connections %d, budget %d", got, budget)
	if got > int64(budget) {
		t.Fatalf("instance opened %d connections, budget is %d", got, budget)
	}
	// the load must have actually filled the pools, or the test proves nothing
	if min := int64(4 + 2 + 2 + 1 + 1 + 1 + bridgeListenConns); got < min {
		t.Fatalf("load reached only %d connections, expected at least %d", got, min)
	}
}
