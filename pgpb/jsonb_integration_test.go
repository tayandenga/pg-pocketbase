package pgpb

import (
	"database/sql"
	"net/url"
	"strings"
	"testing"
	"time"

	validation "github.com/pocketbase/ozzo-validation/v4"
	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/filesystem"
	"github.com/pocketbase/pocketbase/tools/security"
	"github.com/pocketbase/pocketbase/tools/types"
)

func restrictedDatabases(t *testing.T, names ...string) *url.URL {
	t.Helper()
	// Only the fixture creates roles and databases. The app, including
	// bootstrap, migrations, serve hooks and both pools, uses the owner.
	server := getTestPostgresURL(t)
	admin := adminDB(t, server)
	role := "pgpb_owner_" + security.RandomString(16)
	password := security.RandomString(32)
	if _, err := admin.Exec(`CREATE ROLE ` + quoteIdent(role) +
		` LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD '` + password + `'`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP ROLE " + quoteIdent(role)); err != nil {
			t.Error(err)
		}
	})
	for _, name := range names {
		if _, err := admin.Exec("CREATE DATABASE " + quoteIdent(name) + " OWNER " + quoteIdent(role)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { dropTestDB(t, server, name) })
	}
	u := mustParseConnURL(server)
	u.User = url.UserPassword(role, password)
	return u
}

func TestJSONBNonSuperuser(t *testing.T) {
	data, aux := "pgpb_data_"+randomSuffix(), "pgpb_aux_"+randomSuffix()
	u := restrictedDatabases(t, data, aux)
	role := u.User.Username()
	app, err := startTestApp(t, u.String(), data, aux, t.TempDir())
	defer shutdownTestApp(app)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{data, aux} {
		db := closingTestDB(t, u.String(), name)
		var restricted, installed bool
		err := db.QueryRow(`SELECT current_user = $1 AND NOT (rolsuper OR rolcreatedb OR rolcreaterole),
			EXISTS (SELECT 1 FROM pg_opclass WHERE opcname = 'pgpb_json_ops')
			FROM pg_roles WHERE rolname = current_user`, role).Scan(&restricted, &installed)
		if err != nil || !restricted || installed {
			t.Fatalf("%s: restricted=%v, pgpb_json_ops=%v: %v", name, restricted, installed, err)
		}
	}
	seedJSONRecords(t, app)
	checkJSONRecords(t, app, "jsonb")
	checkArrayFilters(t, app)
	checkGeoDistance(t, app)
}

func seedJSONRecords(t *testing.T, app core.App) {
	t.Helper()
	categories := core.NewBaseCollection("categories")
	categories.Fields.Add(&core.TextField{Name: "label"})
	if err := app.Save(categories); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, label := range []string{"a", "b"} {
		r := core.NewRecord(categories)
		r.Set("label", label)
		if err := app.Save(r); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.Id)
	}

	items := core.NewBaseCollection("items")
	items.Fields.Add(
		&core.JSONField{Name: "details"},
		&core.SelectField{Name: "colors", MaxSelect: 2, Values: []string{"red", "blue"}},
		&core.FileField{Name: "photos", MaxSelect: 2},
		&core.RelationField{Name: "categories", CollectionId: categories.Id, MaxSelect: 2},
		&core.GeoPointField{Name: "point"},
	)
	if err := app.Save(items); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		file, err := filesystem.NewFileFromBytes([]byte("sample"), "sample.txt")
		if err != nil {
			t.Fatal(err)
		}
		r := core.NewRecord(items)
		r.Set("details", map[string]any{"rank": i + 1})
		r.Set("colors", []string{"red", "blue"}[i:])
		r.Set("photos", []*filesystem.File{file})
		r.Set("categories", ids[i:])
		r.Set("point", types.GeoPoint{Lat: 10, Lon: 20})
		if err := app.Save(r); err != nil {
			t.Fatal(err)
		}
	}
}

func checkJSONRecords(t *testing.T, app core.App, typ string) {
	t.Helper()
	for _, tc := range []struct {
		filter, sort string
		want         int
		first        string
	}{
		{`categories.label ?= "b"`, "-details.rank", 2, "blue"},
		{`colors:each ?= "red" && photos:length = 1`, "categories.label", 1, "red"},
		{`details.rank = 1 && point.lat = 10`, "id", 1, "red"},
	} {
		records, err := app.FindRecordsByFilter("items", tc.filter, tc.sort, 0, 0)
		if err != nil || len(records) != tc.want {
			t.Fatalf("%s sorted by %s: got %d records, want %d: %v", tc.filter, tc.sort, len(records), tc.want, err)
		}
		if colors := records[0].GetStringSlice("colors"); len(colors) == 0 || colors[0] != tc.first {
			t.Fatalf("%s: first colors = %v, want %s first", tc.filter, colors, tc.first)
		}
	}

	entry := &core.Log{Message: "saved", Data: types.JSONMap[any]{"status": 201}, Created: types.NowDateTime()}
	entry.Id = core.GenerateDefaultRandomId()
	if err := app.AuxSave(entry); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		aux bool
		sql string
	}{
		{false, `SELECT count(*) = 2 AND bool_and(json_extract(details, '$.rank') IS NOT NULL)
			FROM (SELECT DISTINCT * FROM items) i`},
		{false, `SELECT count(*) = 2 FROM items i JOIN categories c
			ON c.id = (i.categories -> 0) AND (i.categories -> 0) = c.id`},
		{false, `SELECT count(*) = 1 FROM (SELECT DISTINCT * FROM "_collections" WHERE name = 'items') c`},
		{true, `SELECT count(*) >= 1 FROM (SELECT DISTINCT * FROM "_logs"
			WHERE json_extract(data, '$.status') = '201'::jsonb) l`},
		{false, `SELECT count(*) = 8 FROM information_schema.columns WHERE table_schema = current_schema()
			AND data_type = {:type} AND ((table_name = '_collections' AND column_name IN ('fields','indexes','options'))
			OR (table_name = 'items' AND column_name IN ('details','colors','photos','categories','point')))`},
		{true, `SELECT count(*) = 1 FROM information_schema.columns WHERE table_schema = current_schema()
			AND table_name = '_logs' AND column_name = 'data' AND data_type = {:type}`},
	} {
		db := app.DB()
		if tc.aux {
			db = app.AuxDB()
		}
		var ok bool
		if err := db.NewQuery(tc.sql).Bind(map[string]any{"type": typ}).Row(&ok); err != nil || !ok {
			t.Fatalf("%s: result=%v, err=%v", tc.sql, ok, err)
		}
	}
}

func bootstrapJSONApp(t *testing.T, dbs settingsTestDBs) *pocketbase.PocketBase {
	t.Helper()
	app := NewWithPostgres(dbs.pgURL, WithDataDBName(dbs.data), WithAuxDBName(dbs.aux),
		WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir()}))
	if err := app.Bootstrap(); err != nil {
		shutdownTestApp(app)
		t.Fatal(err)
	}
	return app
}

func TestJSONBReapply(t *testing.T) {
	for _, tc := range []struct {
		name, schemas string
	}{
		{"record only", ""},
		{"mixed case", `CREATE SCHEMA "CaseSchema"`},
		{"lowercase sibling", `CREATE SCHEMA "CaseSchema"; CREATE SCHEMA caseschema`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbs := newSettingsTestDBs(t, "pgpb_json_reapply")
			if tc.schemas != "" {
				for _, name := range []string{dbs.data, dbs.aux} {
					if _, err := closingTestDB(t, dbs.pgURL, name).Exec(tc.schemas); err != nil {
						t.Fatal(err)
					}
				}
				dbs.pgURL = withQueryParam(t, dbs.pgURL, "search_path", `"CaseSchema"`)
			}

			func() {
				app := bootstrapJSONApp(t, dbs)
				defer shutdownTestApp(app)
				seedJSONRecords(t, app)
				checkJSONRecords(t, app, "jsonb")
				var recorded bool
				err := app.DB().NewQuery(`SELECT EXISTS (SELECT 1 FROM "_migrations"
					WHERE file = '1640988002_jsonb_postgres.go')`).Row(&recorded)
				if err != nil || !recorded {
					t.Fatalf("migration recorded = %v: %v", recorded, err)
				}

				// Leave the migration recorded, as after a rollback to an older writer.
				if _, err := app.DB().NewQuery(`ALTER TABLE items ALTER details TYPE json`).Execute(); err != nil {
					t.Fatal(err)
				}
				if tc.schemas != "" {
					_, err := app.DB().NewQuery(`ALTER TABLE "_collections"
						ALTER fields TYPE json, ALTER indexes TYPE json, ALTER options TYPE json`).Execute()
					if err != nil {
						t.Fatal(err)
					}
				}
			}()
			app := bootstrapJSONApp(t, dbs)
			defer shutdownTestApp(app)
			checkJSONRecords(t, app, "jsonb")
		})
	}
}

func TestJSONBFieldMaxSize(t *testing.T) {
	dbs := newSettingsTestDBs(t, "pgpb_json_size")
	func() {
		app := bootstrapJSONApp(t, dbs)
		defer shutdownTestApp(app)
		articles := core.NewBaseCollection("articles")
		articles.Fields.Add(&core.TextField{Name: "title"}, &core.JSONField{Name: "payload", MaxSize: 7})
		if err := app.Save(articles); err != nil {
			t.Fatal(err)
		}
		t.Run("fresh", func(t *testing.T) { checkJSONFieldMaxSize(t, app) })
		if _, err := app.DB().NewQuery(`ALTER TABLE articles ALTER payload TYPE json`).Execute(); err != nil {
			t.Fatal(err)
		}
	}()

	app := bootstrapJSONApp(t, dbs)
	defer shutdownTestApp(app)
	t.Run("upgraded", func(t *testing.T) { checkJSONFieldMaxSize(t, app) })
}

func checkJSONFieldMaxSize(t *testing.T, app core.App) {
	t.Helper()
	articles := mustCollection(t, app, "articles")
	checkOversize := func(r *core.Record) {
		t.Helper()
		r.Set("payload", `{"a": 2}`)
		err := app.Save(r)
		fields, _ := err.(validation.Errors)
		sizeErr, ok := fields["payload"].(validation.Error)
		if !ok || sizeErr.Code() != "validation_json_size_limit" {
			t.Fatalf("expected JSON size limit, got %v", err)
		}
	}
	checkOversize(core.NewRecord(articles))
	r := core.NewRecord(articles)
	r.Set("payload", `{"a":1}`)
	if err := app.Save(r); err != nil {
		t.Fatal(err)
	}
	loaded, err := app.FindRecordById(articles, r.Id)
	if err != nil {
		t.Fatal(err)
	}
	if raw := loaded.GetRaw("payload").(types.JSONRaw); string(raw) != `{"a": 1}` {
		t.Fatalf("expected expanded jsonb, got %s", raw)
	}
	loaded.Set("title", "updated")
	if err := app.Save(loaded); err != nil {
		t.Fatalf("title-only update: %v", err)
	}
	reloaded, err := app.FindRecordById(articles, r.Id)
	if err != nil {
		t.Fatal(err)
	}
	raw := reloaded.Get("payload").(types.JSONRaw)
	copy(raw, `{"a":12}`)
	err = app.Save(reloaded)
	fields, _ := err.(validation.Errors)
	sizeErr, ok := fields["payload"].(validation.Error)
	if !ok || sizeErr.Code() != "validation_json_size_limit" {
		t.Fatalf("expected JSON size limit on in-place edit, got %v", err)
	}
	after, err := app.FindRecordById(articles, r.Id)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(after.GetRaw("payload").(types.JSONRaw)); got != `{"a": 1}` {
		t.Fatalf("expected stored payload to stay unchanged, got %s", got)
	}
	checkOversize(after)
}

// Recreate the pg.5 schema and its migration history. Also exercise a
// restore that omits the privileged hash class after an in-place upgrade.
func TestJSONBUpgradeFromPG5(t *testing.T) {
	dbs := newSettingsTestDBs(t, "pgpb_json_upgrade")
	func() {
		app := bootstrapJSONApp(t, dbs)
		defer shutdownTestApp(app)
		seedJSONRecords(t, app)
	}()

	data := closingTestDB(t, dbs.pgURL, dbs.data)
	aux := closingTestDB(t, dbs.pgURL, dbs.aux)
	exec := func(db *sql.DB, stmt string) {
		t.Helper()
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	exec(data, `ALTER TABLE "_collections" ALTER fields TYPE json, ALTER indexes TYPE json, ALTER options TYPE json;
		ALTER TABLE items ALTER details TYPE json, ALTER colors TYPE json, ALTER photos TYPE json,
			ALTER categories TYPE json, ALTER point TYPE json;
		CREATE TABLE unrelated (payload json);
		DELETE FROM "_migrations" WHERE file = '1640988002_jsonb_postgres.go'`)
	exec(aux, `ALTER TABLE "_logs" ALTER data TYPE json;
		INSERT INTO "_logs" (message, data) VALUES ('old', '{"url":"a\u0000b","literal":"\\u0000"}')`)

	for _, db := range []*sql.DB{data, aux} {
		exec(db, `CREATE FUNCTION pgpb_json_eq(json, json) RETURNS boolean
				LANGUAGE sql IMMUTABLE STRICT AS 'SELECT $1::text = $2::text';
			CREATE OPERATOR = (LEFTARG = json, RIGHTARG = json, FUNCTION = pgpb_json_eq, COMMUTATOR = =);
			CREATE FUNCTION pgpb_json_hash(json) RETURNS integer
				LANGUAGE sql IMMUTABLE STRICT AS 'SELECT hashtext($1::text)';
			CREATE OPERATOR CLASS pgpb_json_ops DEFAULT FOR TYPE json USING hash AS
				OPERATOR 1 = (json, json), FUNCTION 1 pgpb_json_hash(json)`)
	}
	func() {
		app := bootstrapJSONApp(t, dbs)
		defer shutdownTestApp(app)
		checkJSONRecords(t, app, "json")
	}()

	for _, db := range []*sql.DB{data, aux} {
		exec(db, `DROP OPERATOR CLASS pgpb_json_ops USING hash`)
	}
	app := bootstrapJSONApp(t, dbs)
	defer shutdownTestApp(app)
	checkJSONRecords(t, app, "jsonb")
	var ok bool
	err := aux.QueryRow(`SELECT data->>'url' = 'ab' AND data->>'literal' = '\u0000' FROM "_logs" WHERE message = 'old'`).Scan(&ok)
	if err != nil || !ok {
		t.Fatalf("legacy log conversion: %v, %v", ok, err)
	}
	err = data.QueryRow(`SELECT atttypid = 'json'::regtype FROM pg_attribute WHERE attrelid = 'unrelated'::regclass AND attname = 'payload'`).Scan(&ok)
	if err != nil || !ok {
		t.Fatalf("unrelated JSON column: %v, %v", ok, err)
	}
}

func TestJSONBConversionLockTimeout(t *testing.T) {
	data, aux := "pgpb_data_"+randomSuffix(), "pgpb_aux_"+randomSuffix()
	u := restrictedDatabases(t, data, aux)
	// Keep a regression bounded even if the migration omits lock_timeout.
	dbs := settingsTestDBs{withQueryParam(t, u.String(), "statement_timeout", "20s"), data, aux}
	app := bootstrapJSONApp(t, dbs)
	defer shutdownTestApp(app)
	seedJSONRecords(t, app)
	db := closingTestDB(t, u.String(), data)
	if _, err := db.Exec("ALTER TABLE items ALTER details TYPE json"); err != nil {
		t.Fatal(err)
	}
	holder, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	if _, err := holder.Exec("LOCK TABLE items IN ACCESS SHARE MODE"); err != nil {
		t.Fatal(err)
	}

	run := func(timeout string) error {
		return app.RunInTransaction(func(tx core.App) error {
			if _, err := tx.DB().NewQuery("SELECT set_config('lock_timeout', {:v}, true)").Bind(map[string]any{"v": timeout}).Execute(); err != nil {
				return err
			}
			if err := tx.RunSystemMigrations(); err != nil {
				return err
			}
			var current string
			if err := tx.DB().NewQuery("SHOW lock_timeout").Row(&current); err != nil {
				return err
			}
			if current != timeout {
				t.Errorf("lock timeout changed from %s to %s", timeout, current)
			}
			return nil
		})
	}
	for _, timeout := range []string{"100ms", "0"} {
		start := time.Now()
		err := run(timeout)
		elapsed := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "55P03") {
			t.Fatalf("lock_timeout=%s: expected 55P03, got %v", timeout, err)
		}
		if (timeout == "100ms" && elapsed >= 5*time.Second) || (timeout == "0" && elapsed < 9*time.Second) {
			t.Fatalf("lock_timeout=%s: failed after %v", timeout, elapsed)
		}
	}
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := run("30s"); err != nil {
		t.Fatal(err)
	}
}
