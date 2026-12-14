package pgpb

import (
	"testing"

	"github.com/pocketbase/pocketbase"
)

// TestStart_TriggerFailureFailsStart makes the cache-invalidation trigger
// impossible to install: the start must fail instead of running without
// database-level cache invalidation.
func TestStart_TriggerFailureFailsStart(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	suffix := randomSuffix()
	dataDB, auxDB := "pgpb_trgfail_"+suffix, "pgpb_trgfail_aux_"+suffix
	defer func() {
		dropTestDB(t, pgURL, dataDB)
		dropTestDB(t, pgURL, auxDB)
	}()
	dataDir := t.TempDir()

	first, err := startTestApp(t, pgURL, dataDB, auxDB, dataDir)
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	shutdownTestApp(first)

	// a function with the trigger function's name but another return type,
	// held by a view: it can neither be replaced nor dropped.
	db := closingTestDB(t, pgURL, dataDB)
	for _, stmt := range []string{
		`DROP FUNCTION _pgpb_notify_cache_invalidate() CASCADE`,
		`CREATE FUNCTION _pgpb_notify_cache_invalidate() RETURNS int AS $$ SELECT 1 $$ LANGUAGE sql`,
		`CREATE VIEW trgfail_v AS SELECT _pgpb_notify_cache_invalidate() AS n`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	app := NewWithPostgres(pgURL,
		WithDataDBName(dataDB), WithAuxDBName(auxDB), WithBridge(),
		WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: dataDir}),
	)
	if err := app.Bootstrap(); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	defer shutdownTestApp(app)
	r, err := newTestRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	if err := triggerServe(app, r); err == nil {
		t.Fatal("start succeeded without the cache invalidation trigger")
	} else {
		t.Logf("start failed as expected: %v", err)
	}
}
