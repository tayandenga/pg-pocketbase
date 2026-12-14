package pgpb

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase"
)

// closingTestDB opens dbName and closes it when the test ends.
func closingTestDB(t *testing.T, pgURL, dbName string) *sql.DB {
	t.Helper()
	db := openTestDB(t, pgURL, dbName)
	t.Cleanup(func() { db.Close() })
	return db
}

func startTestApp(t *testing.T, pgURL, dataDB, auxDB, dataDir string) (*pocketbase.PocketBase, error) {
	t.Helper()
	app := NewWithPostgres(pgURL,
		WithDataDBName(dataDB), WithAuxDBName(auxDB), WithBridge(),
		WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: dataDir}),
	)
	if err := app.Bootstrap(); err != nil {
		return app, err
	}
	serveTestApp(t, app)
	return app, nil
}

// forbidDDL installs an event trigger that rejects every DDL statement in
// new sessions of dbName.
func forbidDDL(t *testing.T, pgURL, dbName string) {
	t.Helper()
	db := closingTestDB(t, pgURL, dbName)
	stmts := []string{
		`CREATE FUNCTION pgpb_test_forbid_ddl() RETURNS event_trigger AS $$
		BEGIN
			IF current_setting('pgpb.forbid_ddl', true) = 'on' THEN
				RAISE EXCEPTION 'pgpb test: DDL at start: %', tg_tag;
			END IF;
		END;
		$$ LANGUAGE plpgsql`,
		`CREATE EVENT TRIGGER pgpb_test_forbid_ddl ON ddl_command_start EXECUTE FUNCTION pgpb_test_forbid_ddl()`,
		`ALTER DATABASE ` + quoteIdent(dbName) + ` SET pgpb.forbid_ddl = 'on'`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Skipf("cannot install the DDL guard (needs superuser): %v", err)
		}
	}
}

// TestStart_UnchangedDatabaseSeesNoDDL starts an instance once, forbids DDL
// in both databases and starts a second instance: an ordinary start against
// an unchanged database must not run any DDL.
func TestStart_UnchangedDatabaseSeesNoDDL(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	suffix := randomSuffix()
	dataDB, auxDB := "pgpb_noddl_"+suffix, "pgpb_noddl_aux_"+suffix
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

	forbidDDL(t, pgURL, dataDB)
	forbidDDL(t, pgURL, auxDB)
	for _, name := range []string{dataDB, auxDB} {
		if _, err := closingTestDB(t, pgURL, name).Exec(`CREATE TABLE IF NOT EXISTS "_params" (id text)`); err == nil {
			t.Fatalf("the DDL guard is not active in %s", name)
		}
	}

	second, err := startTestApp(t, pgURL, dataDB, auxDB, dataDir)
	defer shutdownTestApp(second)
	if err != nil {
		t.Fatalf("second start ran DDL: %v", err)
	}
}

// TestStart_TakesNoExclusiveLockOnSettingsTables holds ACCESS SHARE on
// _collections and _params (as any open read transaction does) while a
// second instance starts: the start must not wait for an ACCESS EXCLUSIVE
// lock (DROP TRIGGER takes one).
func TestStart_TakesNoExclusiveLockOnSettingsTables(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	suffix := randomSuffix()
	dataDB, auxDB := "pgpb_nolock_"+suffix, "pgpb_nolock_aux_"+suffix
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

	holder, err := closingTestDB(t, pgURL, dataDB).Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	if _, err := holder.Exec(`LOCK TABLE "_collections", "_params" IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}

	type result struct {
		app *pocketbase.PocketBase
		err error
	}
	done := make(chan result, 1)
	go func() {
		app, err := startTestApp(t, pgURL, dataDB, auxDB, dataDir)
		done <- result{app, err}
	}()

	select {
	case r := <-done:
		defer shutdownTestApp(r.app)
		if r.err != nil {
			t.Fatalf("second start: %v", r.err)
		}
	case <-time.After(20 * time.Second):
		var waiting string
		_ = closingTestDB(t, pgURL, dataDB).QueryRow(`
			SELECT coalesce(string_agg(l.mode || ' on ' || l.relation::regclass::text, ', '), '')
			FROM pg_locks l WHERE NOT l.granted AND l.relation IS NOT NULL`).Scan(&waiting)
		_ = holder.Rollback()
		r := <-done
		shutdownTestApp(r.app)
		t.Fatalf("start blocked behind a read transaction, waiting for: %s", waiting)
	}
}

// TestBootstrapFunctions_DependentsSurviveRestarts builds an index and a view
// on json_extract and runs the bootstrap thirty times: nothing that depends
// on a shim may be dropped or block the start.
func TestBootstrapFunctions_DependentsSurviveRestarts(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	dbName := "pgpb_deps_" + randomSuffix()
	defer dropTestDB(t, pgURL, dbName)

	if err := BootstrapFunctions(pgURL, dbName); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	db := closingTestDB(t, pgURL, dbName)
	for _, stmt := range []string{
		`CREATE TABLE deps_t (data jsonb)`,
		`CREATE INDEX deps_idx ON deps_t (json_extract(data, '$.a'))`,
		`CREATE VIEW deps_v AS SELECT json_extract(data, '$.a') AS a FROM deps_t`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	oids := func() (idx, view int64) {
		if err := db.QueryRow(`SELECT 'deps_idx'::regclass::oid, 'deps_v'::regclass::oid`).Scan(&idx, &view); err != nil {
			t.Fatalf("dependents gone: %v", err)
		}
		return
	}
	idx0, view0 := oids()

	for i := range 30 {
		if err := BootstrapFunctions(pgURL, dbName); err != nil {
			t.Fatalf("restart %d: %v", i+1, err)
		}
	}

	if idx, view := oids(); idx != idx0 || view != view0 {
		t.Fatalf("dependents were recreated: index %d->%d, view %d->%d", idx0, idx, view0, view)
	}
}

// TestBootstrapFunctions_ReturnTypeChange replaces a shim whose return type
// changed (as json_extract did between overlay versions): without dependents
// it is dropped and recreated; with a dependent the start fails naming it.
func TestBootstrapFunctions_ReturnTypeChange(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	dbName := "pgpb_rettype_" + randomSuffix()
	defer dropTestDB(t, pgURL, dbName)

	if err := BootstrapFunctions(pgURL, dbName); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	db := closingTestDB(t, pgURL, dbName)
	oldShim := func() {
		t.Helper()
		for _, stmt := range []string{
			`DROP FUNCTION json_extract(text, text)`,
			`CREATE FUNCTION json_extract(p_input text, p_path text) RETURNS text AS $$ SELECT 'old'::text $$ LANGUAGE sql IMMUTABLE`,
		} {
			if _, err := db.Exec(stmt); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
	}
	returnType := func() string {
		var rt string
		if err := db.QueryRow(`SELECT pg_get_function_result(to_regprocedure($1))`, "json_extract(text, text)").Scan(&rt); err != nil {
			t.Fatal(err)
		}
		return rt
	}

	oldShim()
	if err := BootstrapFunctions(pgURL, dbName); err != nil {
		t.Fatalf("bootstrap over the old shim: %v", err)
	}
	if rt := returnType(); rt != "jsonb" {
		t.Fatalf("json_extract(text, text) returns %s, want jsonb", rt)
	}

	oldShim()
	if _, err := db.Exec(`CREATE VIEW rettype_v AS SELECT json_extract('{}'::text, '$.a') AS a`); err != nil {
		t.Fatal(err)
	}
	err := BootstrapFunctions(pgURL, dbName)
	if err == nil || !strings.Contains(err.Error(), "rettype_v") {
		t.Fatalf("expected a failure naming the dependent view, got %v", err)
	}
	if rt := returnType(); rt != "text" {
		t.Fatalf("the failed start changed the function: returns %s", rt)
	}
}
