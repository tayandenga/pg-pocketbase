package pgpb

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/security"
)

// 32 characters, as AES-256 needs (security.Encrypt).
const (
	testSettingsKey      = "pgpb-test-settings-key-32-chars!"
	testSettingsOtherKey = "pgpb-test-other-key-of-32-chars!"
)

// settingsTestDBs names a data/aux pair that is dropped when the test ends.
type settingsTestDBs struct {
	pgURL, data, aux string
}

func newSettingsTestDBs(t *testing.T, prefix string) settingsTestDBs {
	t.Helper()
	pgURL := getTestPostgresURL(t)
	suffix := randomSuffix()
	dbs := settingsTestDBs{
		pgURL: pgURL,
		data:  prefix + "_" + suffix,
		aux:   prefix + "_aux_" + suffix,
	}
	t.Cleanup(func() {
		dropTestDB(t, pgURL, dbs.data)
		dropTestDB(t, pgURL, dbs.aux)
	})
	return dbs
}

// settingsKeyEnv sets the encryption variable the test apps read, or clears
// it when key is empty. Each test gets its own variable name.
func settingsKeyEnv(t *testing.T, key string) string {
	t.Helper()
	name := "PGPB_TEST_SETTINGS_KEY_" + strings.ToUpper(strings.NewReplacer("/", "_", " ", "_", "-", "_").Replace(t.Name()))
	t.Setenv(name, key)
	return name
}

// startSettingsApp boots an instance (and runs its serve hooks, so the
// bridge and its triggers are up) with the given encryption variable. Every
// instance gets its own data directory, so PocketBase's file-based notify
// watcher cannot carry a change between instances; only the bridge can.
func startSettingsApp(t *testing.T, dbs settingsTestDBs, encryptionEnv, appName string) (*pocketbase.PocketBase, error) {
	t.Helper()
	pgURL := dbs.pgURL
	if appName != "" {
		pgURL = withQueryParam(t, pgURL, "application_name", appName)
	}
	app := NewWithPostgres(pgURL,
		WithDataDBName(dbs.data), WithAuxDBName(dbs.aux), WithBridge(),
		WithPocketBaseConfig(pocketbase.Config{
			DefaultDataDir:       t.TempDir(),
			DefaultEncryptionEnv: encryptionEnv,
		}),
	)
	if err := app.Bootstrap(); err != nil {
		shutdownTestApp(app)
		return nil, err
	}
	serveTestApp(t, app)
	return app, nil
}

func mustStartSettingsApp(t *testing.T, dbs settingsTestDBs, encryptionEnv, appName string) *pocketbase.PocketBase {
	t.Helper()
	app, err := startSettingsApp(t, dbs, encryptionEnv, appName)
	if err != nil {
		t.Fatalf("start %s: %v", appName, err)
	}
	t.Cleanup(func() { shutdownTestApp(app) })
	return app
}

// storedSettings returns the text in _params.value and the column type.
func storedSettings(t *testing.T, db *sql.DB) (value, columnType string) {
	t.Helper()
	err := db.QueryRow(`SELECT value::text, format_type(a.atttypid, a.atttypmod)
		FROM "_params" p, pg_attribute a
		WHERE p.id = 'settings' AND a.attrelid = '"_params"'::regclass AND a.attname = 'value'`).Scan(&value, &columnType)
	if err != nil {
		t.Fatalf("read _params: %v", err)
	}
	return value, columnType
}

// assertPlainSettings: the column holds the JSON document itself.
func assertPlainSettings(t *testing.T, db *sql.DB, wantAppName string) {
	t.Helper()
	value, _ := storedSettings(t, db)
	var doc map[string]any
	if err := json.Unmarshal([]byte(value), &doc); err != nil {
		t.Fatalf("stored settings are not JSON text (%.40q…): %v", value, err)
	}
	meta, _ := doc["meta"].(map[string]any)
	if wantAppName != "" && (meta == nil || meta["appName"] != wantAppName) {
		t.Fatalf("stored settings carry app name %v, want %q", meta["appName"], wantAppName)
	}
}

// assertEncryptedSettings: the column holds security.Encrypt output that
// decrypts with key into the settings JSON.
func assertEncryptedSettings(t *testing.T, db *sql.DB, key, wantAppName string) {
	t.Helper()
	value, _ := storedSettings(t, db)
	if json.Valid([]byte(value)) {
		t.Fatalf("stored settings are plain JSON, want the encrypted form: %.60q…", value)
	}
	plain, err := security.Decrypt(value, key)
	if err != nil {
		t.Fatalf("stored settings do not decrypt with the key: %v (%.40q…)", err, value)
	}
	var doc map[string]any
	if err := json.Unmarshal(plain, &doc); err != nil {
		t.Fatalf("decrypted settings are not JSON: %v", err)
	}
	meta, _ := doc["meta"].(map[string]any)
	if wantAppName != "" && (meta == nil || meta["appName"] != wantAppName) {
		t.Fatalf("stored settings carry app name %v, want %q", meta["appName"], wantAppName)
	}
}

// saveAppName saves the settings with a new app name. The copy is made
// with Merge, which reads under the settings lock; Clone and direct field
// reads also touch fields a concurrent reload (the instance's own bridge
// trigger) writes without it.
func saveAppName(t *testing.T, app core.App, name string) {
	t.Helper()
	settings := &core.Settings{}
	if err := settings.Merge(app.Settings()); err != nil {
		t.Fatal(err)
	}
	settings.Meta.AppName = name
	if err := app.Save(settings); err != nil {
		t.Fatalf("save settings: %v", err)
	}
}

// appNameOf reads the loaded app name under the settings lock.
func appNameOf(t *testing.T, app core.App) string {
	t.Helper()
	var doc struct {
		Meta struct {
			AppName string `json:"appName"`
		} `json:"meta"`
	}
	if err := json.Unmarshal([]byte(app.Settings().String()), &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Meta.AppName
}

// reshapeAsPG1 turns a database created by this version into the shape
// v0.40.6-pg.1 (and v0.37.3-pg*) left behind: _params.value typed JSON and
// the column migration not applied.
func reshapeAsPG1(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, stmt := range []string{
		`ALTER TABLE "_params" ALTER COLUMN "value" TYPE JSON USING "value"::json`,
		`DELETE FROM "_migrations" WHERE "file" = '` + paramsValueTextMigration + `'`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("reshape as pg.1 (%s): %v", stmt, err)
		}
	}
	if _, typ := storedSettings(t, db); typ != "json" {
		t.Fatalf("reshape left the column as %s", typ)
	}
}

// paramsValueTextMigration is the system migration that brings the column
// to TEXT on databases created before it existed.
const paramsValueTextMigration = "1640988001_params_value_text_postgres.go"

// TestSettingsEncryption_BootsFromEmpty is the regression test: a fresh
// database, the encryption variable set. PocketBase stores the settings as
// security.Encrypt output (base64, not JSON); a JSON column refused it with
// 22P02 in the first settings save of Bootstrap.
func TestSettingsEncryption_BootsFromEmpty(t *testing.T) {
	dbs := newSettingsTestDBs(t, "pgpb_enc_empty")
	env := settingsKeyEnv(t, testSettingsKey)

	app := mustStartSettingsApp(t, dbs, env, "")

	db := closingTestDB(t, dbs.pgURL, dbs.data)
	if _, typ := storedSettings(t, db); typ != "text" {
		t.Fatalf("_params.value is %s, want text", typ)
	}
	assertEncryptedSettings(t, db, testSettingsKey, "")

	saveAppName(t, app, "enc-empty")
	if err := app.ReloadSettings(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got := appNameOf(t, app); got != "enc-empty" {
		t.Fatalf("app name after reload %q", got)
	}
	assertEncryptedSettings(t, db, testSettingsKey, "enc-empty")
}

// TestSettingsEncryption_SecondInstanceSeesChange: with the key set, a
// change saved on one instance reaches another instance on the same
// database through the bridge (trigger NOTIFY + reload).
func TestSettingsEncryption_SecondInstanceSeesChange(t *testing.T) {
	forEachSettingsMode(t, func(t *testing.T, key string) {
		dbs := newSettingsTestDBs(t, "pgpb_enc_bridge")
		env := settingsKeyEnv(t, key)

		a := mustStartSettingsApp(t, dbs, env, "")
		b := mustStartSettingsApp(t, dbs, env, "")

		var bAppName atomic.Value
		bAppName.Store("")
		b.OnSettingsReload().BindFunc(func(e *core.SettingsReloadEvent) error {
			err := e.Next()
			bAppName.Store(e.App.Settings().Meta.AppName)
			return err
		})

		want := "bridge-" + randomSuffix()
		saveAppName(t, a, want)
		if err := a.ReloadSettings(); err != nil {
			t.Fatalf("reload a: %v", err)
		}
		if got := appNameOf(t, a); got != want {
			t.Fatalf("a after reload: app name %q, want %q", got, want)
		}

		deadline := time.Now().Add(10 * time.Second)
		for bAppName.Load().(string) != want {
			if time.Now().After(deadline) {
				t.Fatalf("b did not see the change: app name %q, want %q", bAppName.Load(), want)
			}
			time.Sleep(50 * time.Millisecond)
		}

		db := closingTestDB(t, dbs.pgURL, dbs.data)
		if key != "" {
			assertEncryptedSettings(t, db, key, want)
		} else {
			assertPlainSettings(t, db, want)
		}
	})
}

// TestSettingsPlain_StoredAsJSONText: without a key the column holds the
// JSON document as text, both from the first save and from a later one
// (DBExport hands the driver a []byte; it must not land as a bytea literal).
func TestSettingsPlain_StoredAsJSONText(t *testing.T) {
	dbs := newSettingsTestDBs(t, "pgpb_plain")
	env := settingsKeyEnv(t, "")

	app := mustStartSettingsApp(t, dbs, env, "")
	db := closingTestDB(t, dbs.pgURL, dbs.data)

	value, typ := storedSettings(t, db)
	if typ != "text" {
		t.Fatalf("_params.value is %s, want text", typ)
	}
	if !strings.HasPrefix(value, "{") {
		t.Fatalf("first save stored %.40q…, want the JSON text", value)
	}
	assertPlainSettings(t, db, "")

	saveAppName(t, app, "plain-text")
	value, _ = storedSettings(t, db)
	if !strings.HasPrefix(value, "{") {
		t.Fatalf("second save stored %.40q…, want the JSON text", value)
	}
	assertPlainSettings(t, db, "plain-text")
}

// TestSettingsEncryption_KeyAddedLater: plain settings are stored, then the
// key is set. The instance boots (PocketBase decodes plain JSON first), the
// next save stores the encrypted form and reloads work — as on SQLite.
func TestSettingsEncryption_KeyAddedLater(t *testing.T) {
	dbs := newSettingsTestDBs(t, "pgpb_enc_later")
	env := settingsKeyEnv(t, "")

	plain, err := startSettingsApp(t, dbs, env, "")
	if err != nil {
		t.Fatalf("plain start: %v", err)
	}
	saveAppName(t, plain, "before-key")
	shutdownTestApp(plain)

	db := closingTestDB(t, dbs.pgURL, dbs.data)
	assertPlainSettings(t, db, "before-key")

	t.Setenv(env, testSettingsKey)
	app := mustStartSettingsApp(t, dbs, env, "")
	if got := appNameOf(t, app); got != "before-key" {
		t.Fatalf("app name after adding the key %q", got)
	}
	saveAppName(t, app, "after-key")
	assertEncryptedSettings(t, db, testSettingsKey, "after-key")
	if err := app.ReloadSettings(); err != nil {
		t.Fatalf("reload: %v", err)
	}

	again, err := startSettingsApp(t, dbs, env, "")
	if err != nil {
		t.Fatalf("restart with the key: %v", err)
	}
	defer shutdownTestApp(again)
	if got := appNameOf(t, again); got != "after-key" {
		t.Fatalf("app name after restart %q", got)
	}
}

// TestSettingsColumn_UpgradesPG1Database: a database left by v0.40.6-pg.1
// (value typed JSON, plain settings stored, the bridge trigger installed) is
// converted in place at the first start, with the key and without: the
// stored text is unchanged and the NOTIFY trigger on _params still fires.
func TestSettingsColumn_UpgradesPG1Database(t *testing.T) {
	forEachSettingsMode(t, func(t *testing.T, key string) {
		dbs := newSettingsTestDBs(t, "pgpb_pg1")
		env := settingsKeyEnv(t, "")

		first, err := startSettingsApp(t, dbs, env, "")
		if err != nil {
			t.Fatalf("first start: %v", err)
		}
		saveAppName(t, first, "pg1-"+randomSuffix())
		shutdownTestApp(first)

		db := closingTestDB(t, dbs.pgURL, dbs.data)
		reshapeAsPG1(t, db)
		before, _ := storedSettings(t, db)

		t.Setenv(env, key)
		app := mustStartSettingsApp(t, dbs, env, "")

		after, typ := storedSettings(t, db)
		if typ != "text" {
			t.Fatalf("after the start _params.value is %s, want text", typ)
		}
		if after != before {
			t.Fatalf("the stored text changed in the conversion:\nbefore %q\nafter  %q", before, after)
		}

		var applied int
		if err := db.QueryRow(`SELECT count(*) FROM "_migrations" WHERE "file" = $1`, paramsValueTextMigration).Scan(&applied); err != nil {
			t.Fatal(err)
		}
		if applied != 1 {
			t.Fatalf("column migration recorded %d times", applied)
		}

		notified := listenOnce(t, dbs, "cache_invalidate")
		saveAppName(t, app, "pg1-after")
		select {
		case payload := <-notified:
			if payload != "_params" {
				t.Fatalf("notification payload %q", payload)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the _params trigger did not notify after the conversion")
		}

		if key != "" {
			assertEncryptedSettings(t, db, key, "pg1-after")
		} else {
			assertPlainSettings(t, db, "pg1-after")
		}
		if err := app.ReloadSettings(); err != nil {
			t.Fatalf("reload: %v", err)
		}
	})
}

// TestSettingsColumn_ConcurrentUpgrade: two instances start together
// against a pg.1-shaped database. Both boot; the column is altered once.
func TestSettingsColumn_ConcurrentUpgrade(t *testing.T) {
	dbs := newSettingsTestDBs(t, "pgpb_pg1_race")
	env := settingsKeyEnv(t, "")

	first, err := startSettingsApp(t, dbs, env, "")
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	shutdownTestApp(first)

	db := closingTestDB(t, dbs.pgURL, dbs.data)
	reshapeAsPG1(t, db)
	for _, stmt := range []string{
		`CREATE TABLE pgpb_test_alter_log (tag text, at timestamptz DEFAULT now())`,
		`CREATE FUNCTION pgpb_test_log_alter() RETURNS event_trigger AS $$
		DECLARE r record;
		BEGIN
			FOR r IN SELECT * FROM pg_event_trigger_ddl_commands() LOOP
				IF r.object_identity = 'public._params' THEN
					INSERT INTO pgpb_test_alter_log (tag) VALUES (r.command_tag);
				END IF;
			END LOOP;
		END;
		$$ LANGUAGE plpgsql`,
		`CREATE EVENT TRIGGER pgpb_test_log_alter ON ddl_command_end WHEN TAG IN ('ALTER TABLE') EXECUTE FUNCTION pgpb_test_log_alter()`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Skipf("cannot install the ALTER log (needs superuser): %v", err)
		}
	}

	t.Setenv(env, testSettingsKey)

	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, 2)
	apps := make([]*pocketbase.PocketBase, 2)
	for i := range apps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			app := NewWithPostgres(dbs.pgURL,
				WithDataDBName(dbs.data), WithAuxDBName(dbs.aux),
				WithPocketBaseConfig(pocketbase.Config{
					DefaultDataDir:       t.TempDir(),
					DefaultEncryptionEnv: env,
				}),
			)
			errs[i] = app.Bootstrap()
			apps[i] = app
		}()
	}
	close(start)
	wg.Wait()
	for i, app := range apps {
		defer shutdownTestApp(app)
		if errs[i] != nil {
			t.Fatalf("instance %d: %v", i, errs[i])
		}
	}

	var alters int
	if err := db.QueryRow(`SELECT count(*) FROM pgpb_test_alter_log`).Scan(&alters); err != nil {
		t.Fatal(err)
	}
	if alters != 1 {
		t.Fatalf("_params was altered %d times, want once", alters)
	}
	if _, typ := storedSettings(t, db); typ != "text" {
		t.Fatalf("_params.value is %s, want text", typ)
	}
	saveAppName(t, apps[0], "race-after")
	assertEncryptedSettings(t, db, testSettingsKey, "race-after")
}

// TestSettingsColumn_UpgradeGivesUpBehindALock: the conversion needs an
// exclusive lock on _params. When a long transaction holds the table, the
// start fails after the lock timeout (55P03) instead of waiting forever,
// and the next start converts the column.
func TestSettingsColumn_UpgradeGivesUpBehindALock(t *testing.T) {
	dbs := newSettingsTestDBs(t, "pgpb_pg1_lock")
	env := settingsKeyEnv(t, "")

	first, err := startSettingsApp(t, dbs, env, "")
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	shutdownTestApp(first)

	db := closingTestDB(t, dbs.pgURL, dbs.data)
	reshapeAsPG1(t, db)

	holder, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(`LOCK TABLE "_params" IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}

	began := time.Now()
	_, err = startSettingsApp(t, dbs, env, "")
	took := time.Since(began)
	_ = holder.Rollback()
	if err == nil {
		t.Fatal("the start succeeded while the table was locked; the conversion did not run")
	}
	if !strings.Contains(err.Error(), "55P03") {
		t.Fatalf("start failed with %v, want a lock timeout (55P03)", err)
	}
	if took < 9*time.Second || took > 30*time.Second {
		t.Fatalf("the start gave up after %s, want about 10s", took)
	}

	mustStartSettingsApp(t, dbs, env, "")
	if _, typ := storedSettings(t, db); typ != "text" {
		t.Fatalf("_params.value is %s after the second start, want text", typ)
	}
}

// TestSettingsColumn_NoDDLWhenAlreadyText: a database whose column is
// already TEXT but which has no record of the column migration (converted
// by hand, or created by a build that typed it TEXT) starts without DDL.
func TestSettingsColumn_NoDDLWhenAlreadyText(t *testing.T) {
	dbs := newSettingsTestDBs(t, "pgpb_text_noddl")
	env := settingsKeyEnv(t, "")

	first, err := startSettingsApp(t, dbs, env, "")
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	shutdownTestApp(first)

	db := closingTestDB(t, dbs.pgURL, dbs.data)
	if _, err := db.Exec(`DELETE FROM "_migrations" WHERE "file" = $1`, paramsValueTextMigration); err != nil {
		t.Fatal(err)
	}
	forbidDDL(t, dbs.pgURL, dbs.data)
	forbidDDL(t, dbs.pgURL, dbs.aux)

	app, err := startSettingsApp(t, dbs, env, "")
	if err != nil {
		t.Fatalf("start ran DDL: %v", err)
	}
	defer shutdownTestApp(app)

	var applied int
	if err := db.QueryRow(`SELECT count(*) FROM "_migrations" WHERE "file" = $1`, paramsValueTextMigration).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if applied != 1 {
		t.Fatalf("column migration recorded %d times, want 1", applied)
	}
}

// TestSettingsEncryption_WrongKey: settings encrypted with one key, the
// instance started with another. PocketBase fails the start the same way it
// does on SQLite: plain decoding fails, decryption with the wrong key fails
// AES-GCM authentication ("cipher: message authentication failed").
func TestSettingsEncryption_WrongKey(t *testing.T) {
	dbs := newSettingsTestDBs(t, "pgpb_enc_wrong")
	env := settingsKeyEnv(t, testSettingsKey)

	first, err := startSettingsApp(t, dbs, env, "")
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	saveAppName(t, first, "wrong-key")
	shutdownTestApp(first)

	t.Setenv(env, testSettingsOtherKey)
	app, err := startSettingsApp(t, dbs, env, "")
	if err == nil {
		shutdownTestApp(app)
		t.Fatal("started with the wrong key")
	}
	if !strings.Contains(err.Error(), "cipher: message authentication failed") {
		t.Fatalf("wrong key failed with %v, want the AES-GCM authentication error", err)
	}

	t.Setenv(env, "")
	app, err = startSettingsApp(t, dbs, env, "")
	if err == nil {
		shutdownTestApp(app)
		t.Fatal("started without a key against encrypted settings")
	}
	if !strings.Contains(err.Error(), "missing encryption key") {
		t.Fatalf("no key failed with %v, want PocketBase's missing-key error", err)
	}
}

// forEachSettingsMode runs fn once with the settings encryption key set and
// once without it, so the mode real deployments use is always covered.
func forEachSettingsMode(t *testing.T, fn func(t *testing.T, key string)) {
	t.Helper()
	t.Run("encrypted", func(t *testing.T) { fn(t, testSettingsKey) })
	t.Run("plain", func(t *testing.T) { fn(t, "") })
}

// listenOnce opens its own connection, LISTENs on channel and delivers the
// first payload.
func listenOnce(t *testing.T, dbs settingsTestDBs, channel string) <-chan string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	u := mustParseConnURL(dbs.pgURL)
	u.Path = "/" + dbs.data
	conn, err := pgx.Connect(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	if _, err := conn.Exec(ctx, "LISTEN "+channel); err != nil {
		t.Fatal(err)
	}
	out := make(chan string, 1)
	go func() {
		n, err := conn.WaitForNotification(ctx)
		if err == nil {
			out <- n.Payload
		}
	}()
	return out
}
