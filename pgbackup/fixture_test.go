package pgbackup

import (
	"crypto/sha256"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/filesystem"
	"github.com/pocketbase/pocketbase/tools/types"
)

const (
	testPassword  = "sample password for backups"
	testJSON      = `{"rank":2,"note":"x"}`
	exactNumber   = "123456789012345678901234567890"
	tinyJSON      = `{"n":1e-9}`
	testDate      = "2024-06-07 08:09:10.123Z"
	logID         = "log123456789012"
	encryptionEnv = "BACKUP_TEST_ENCRYPTION"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func stopApp(app core.App) {
	_ = app.OnTerminate().Trigger(&core.TerminateEvent{App: app})
	_ = app.ClearBootstrap()
}

// This fixture is also compiled against the unmodified upstream module.
func seed(t *testing.T, app core.App, postgres bool) {
	settings, err := app.Settings().Clone()
	check(t, err)
	settings.Meta.AppName = "Portable records"
	check(t, app.Save(settings))
	_, err = app.DB().NewQuery(`INSERT INTO _migrations (file,applied) VALUES ('custom.go',1728000000123456)`).Execute()
	check(t, err)

	auth := core.NewAuthCollection("authors")
	check(t, app.Save(auth))
	super, err := app.FindCollectionByNameOrId("_superusers")
	check(t, err)
	for _, c := range []*core.Collection{auth, super} {
		r := core.NewRecord(c)
		r.SetEmail(settings.Meta.SenderAddress)
		r.SetPassword(testPassword)
		r.SetVerified(true)
		r.SetEmailVisibility(true)
		check(t, app.Save(r))
	}

	tags := core.NewBaseCollection("labels")
	tags.Fields.Add(&core.TextField{Name: "title"})
	check(t, app.Save(tags))
	var ids []string
	for _, label := range []string{"one", "two"} {
		r := core.NewRecord(tags)
		r.Set("title", label)
		check(t, app.Save(r))
		ids = append(ids, r.Id)
	}

	col := core.NewBaseCollection("articles")
	col.Fields.Add(
		&core.TextField{Name: "title"}, &core.NumberField{Name: "amount"},
		&core.BoolField{Name: "published"}, &core.EmailField{Name: "contact"},
		&core.URLField{Name: "website"}, &core.EditorField{Name: "body"},
		&core.DateField{Name: "startDate"}, &core.AutodateField{Name: "created", OnCreate: true},
		&core.AutodateField{Name: "updated", OnCreate: true, OnUpdate: true},
		&core.SelectField{Name: "color", MaxSelect: 1, Values: []string{"red", "blue"}},
		&core.SelectField{Name: "colors", MaxSelect: 2, Values: []string{"red", "blue"}},
		&core.RelationField{Name: "label", CollectionId: tags.Id, MaxSelect: 1},
		&core.RelationField{Name: "labels", CollectionId: tags.Id, MaxSelect: 2},
		&core.FileField{Name: "cover", MaxSelect: 1}, &core.FileField{Name: "photos", MaxSelect: 2},
		&core.JSONField{Name: "details", MaxSize: int64(len(testJSON))}, &core.GeoPointField{Name: "point"},
		&core.JSONField{Name: "precise"}, &core.JSONField{Name: "tiny", MaxSize: 10},
	)
	col.AddIndex("idx_articles_title", true, "title", "title != ';'")
	col.Indexes[0] = strings.Replace(col.Indexes[0], "INDEX ", "INDEX IF NOT EXISTS ", 1)
	col.AddIndex("idx_articles_date", false, `"startDate" DESC, amount`, "")
	check(t, app.Save(col))

	file := func(body string) *filesystem.File {
		f, err := filesystem.NewFileFromBytes([]byte(body), "sample.txt")
		check(t, err)
		return f
	}
	r := core.NewRecord(col)
	r.Set("title", "first")
	r.Set("amount", 123.125)
	r.Set("published", true)
	r.Set("contact", settings.Meta.SenderAddress)
	r.Set("website", settings.Meta.AppURL)
	r.Set("body", "<p>Text</p>")
	r.Set("startDate", testDate)
	r.Set("color", "red")
	r.Set("colors", []string{"blue", "red"})
	r.Set("label", ids[1])
	r.Set("labels", ids)
	r.Set("cover", file("cover"))
	r.Set("photos", []*filesystem.File{file("a"), file("b")})
	r.Set("details", testJSON)
	r.Set("tiny", tinyJSON)
	if postgres {
		r.Set("precise", exactNumber)
	}
	r.Set("point", types.GeoPoint{Lat: 10, Lon: 20})
	check(t, app.Save(r))
	if !postgres {
		// Avoid numeric affinity when preparing the SQLite source fixture.
		_, err := app.DB().NewQuery(`UPDATE articles SET precise=CAST('` + exactNumber + `' AS BLOB) WHERE title='first'`).Execute()
		check(t, err)
	}
	other := core.NewRecord(col)
	other.Set("title", "second")
	other.Set("amount", -2)
	other.Set("precise", 3456)
	check(t, app.Save(other))
	view := core.NewViewCollection("headlines")
	view.ViewQuery = `SELECT id,title FROM articles WHERE published = TRUE`
	check(t, app.Save(view))
	ranked := core.NewViewCollection("ranked")
	alias := "displayName"
	if postgres {
		alias = `"displayName"`
	}
	ranked.ViewQuery = `SELECT (ROW_NUMBER() OVER (ORDER BY title)) AS id, title AS ` + alias + ` FROM articles WHERE title != ';'`
	check(t, app.Save(ranked))
	dependent := core.NewViewCollection("dependent")
	dependent.ViewQuery = `SELECT id, ` + alias + ` FROM ranked`
	check(t, app.Save(dependent))
	// Exercise out-of-order dependencies in both conversion directions.
	_, err = app.DB().NewQuery(`UPDATE _collections SET created='2000-01-01 00:00:00.000Z' WHERE name='dependent'`).Execute()
	check(t, err)

	// The application owns this collection, even during a scoped log restore.
	records := core.NewBaseCollection("_logs")
	records.Fields.Add(&core.TextField{Name: "tenant"})
	check(t, app.Save(records))
	for _, name := range []string{"alpha", "beta"} {
		row := core.NewRecord(records)
		row.Set("tenant", name)
		check(t, app.Save(row))
	}

	log := &core.Log{Message: "ready", Level: 4, Created: types.NowDateTime(), Data: types.JSONMap[any]{"attr": "ok", "literal": `\u0000`}}
	log.Id = logID
	check(t, app.AuxSave(log))
	if !postgres {
		long := &core.Log{Message: longMessage(), Level: 4, Created: types.NowDateTime()}
		long.Id = "long12345678901"
		check(t, app.AuxSave(long))
	}
}

func longMessage() string {
	var message strings.Builder
	for i := range 100 {
		fmt.Fprintf(&message, "%x", sha256.Sum256([]byte{byte(i)}))
	}
	return message.String()
}

// Include generated and hidden values in a digest passed between processes.
func verify(t *testing.T, app core.App, postgres, logs bool) string {
	t.Helper()
	h := sha256.New()
	settings := app.Settings()
	if settings.Meta.AppName != "Portable records" {
		t.Fatal("settings lost")
	}
	var raw string
	check(t, app.DB().NewQuery("SELECT value FROM _params WHERE id='settings'").Row(&raw))
	fmt.Fprint(h, raw)
	collections, err := app.FindAllCollections()
	check(t, err)
	if len(collections) < 10 {
		t.Fatal("missing collections")
	}
	records, err := app.FindRecordsByFilter("_logs", "", "tenant", 0, 0)
	check(t, err)
	if len(records) != 2 || records[0].GetString("tenant") != "alpha" || records[1].GetString("tenant") != "beta" {
		t.Fatal("application _logs records were filtered or reassigned")
	}
	fmt.Fprint(h, records[0].Id, records[1].Id)
	for _, name := range []string{"authors", "_superusers"} {
		rs, err := app.FindAllRecords(name)
		check(t, err)
		if len(rs) != 1 || !rs[0].ValidatePassword(testPassword) || rs[0].Email() != settings.Meta.SenderAddress || !rs[0].Verified() || !rs[0].EmailVisibility() {
			t.Fatalf("invalid auth in %s", name)
		}
		r := rs[0]
		fmt.Fprint(h, r.Id, r.TokenKey(), r.GetRaw("password").(*core.PasswordFieldValue).Hash)
	}
	var migrations, overlays int
	check(t, app.DB().NewQuery("SELECT count(*) FROM _migrations WHERE file='custom.go' AND applied=1728000000123456").Row(&migrations))
	check(t, app.DB().NewQuery("SELECT count(*) FROM _migrations WHERE file LIKE '%_postgres.go'").Row(&overlays))
	if migrations != 1 || postgres && overlays != 3 || !postgres && overlays != 0 {
		t.Fatalf("migration counts %d/%d", migrations, overlays)
	}
	indexes, err := app.TableIndexes("articles")
	check(t, err)
	if indexes["idx_articles_title"] == "" || indexes["idx_articles_date"] == "" {
		t.Fatal("missing indexes")
	}
	all, err := app.FindAllRecords("articles")
	check(t, err)
	if len(all) != 2 {
		t.Fatal("missing rows")
	}
	rs, err := app.FindRecordsByFilter("articles", `amount > -5`, "-amount", 0, 0)
	check(t, err)
	if len(rs) != 2 || rs[1].GetString("title") != "second" || rs[1].GetBool("published") {
		t.Fatal("bad filter or sort")
	}
	r := rs[0]
	if r.GetString("title") != "first" || r.GetFloat("amount") != 123.125 || !r.GetBool("published") ||
		r.GetString("contact") != settings.Meta.SenderAddress || r.GetString("website") != settings.Meta.AppURL ||
		r.GetString("body") != "<p>Text</p>" || r.GetDateTime("startDate").String() != testDate ||
		r.GetDateTime("created").IsZero() || r.GetDateTime("updated").IsZero() ||
		r.GetString("color") != "red" || !slices.Equal(r.GetStringSlice("colors"), []string{"blue", "red"}) ||
		r.GetGeoPoint("point") != (types.GeoPoint{Lat: 10, Lon: 20}) {
		t.Fatal("field mismatch")
	}
	fmt.Fprint(h, r.Id, rs[1].Id, r.GetDateTime("created"), r.GetDateTime("updated"))
	labels, err := app.FindRecordsByFilter("labels", "", "title", 0, 0)
	check(t, err)
	if len(labels) != 2 || r.GetString("label") != labels[1].Id || !slices.Equal(r.GetStringSlice("labels"), []string{labels[0].Id, labels[1].Id}) {
		t.Fatal("relation mismatch")
	}
	fmt.Fprint(h, r.GetStringSlice("labels"))
	filtered, err := app.FindRecordsByFilter("articles", `details.rank = 2 && label.title = "two" && point.lon = 20`, "id", 0, 0)
	check(t, err)
	if len(filtered) != 1 || filtered[0].Id != r.Id {
		t.Fatal("JSON or relation filter")
	}
	details := strings.ReplaceAll(r.GetRaw("details").(types.JSONRaw).String(), " ", "")
	if details != testJSON && details != `{"note":"x","rank":2}` {
		t.Fatalf("JSON mismatch %s", details)
	}
	if got := r.GetRaw("precise").(types.JSONRaw).String(); got != exactNumber {
		t.Fatalf("numeric JSON scalar changed to %s", got)
	}
	if got := rs[1].GetRaw("precise").(types.JSONRaw).String(); got != "3456" {
		t.Fatalf("ordinary numeric JSON scalar changed to %s", got)
	}
	matched, err := app.FindRecordsByFilter("articles", `precise = 3456`, "", 0, 0)
	check(t, err)
	if len(matched) != 1 || matched[0].Id != rs[1].Id {
		t.Fatalf("expected filter precise = 3456 to match 1 row, got %d", len(matched))
	}
	mismatched, err := app.FindRecordsByFilter("articles", `precise = 456`, "", 0, 0)
	check(t, err)
	if len(mismatched) != 0 {
		t.Fatalf("expected filter precise = 456 to match 0 rows, got %d", len(mismatched))
	}
	if got := r.GetRaw("tiny").(types.JSONRaw).String(); !postgres && got != tinyJSON {
		t.Fatalf("unexpected JSON number representation %s", got)
	}
	check(t, app.Validate(r))
	view, err := app.FindAllRecords("headlines")
	check(t, err)
	if len(view) != 1 || view[0].Id != r.Id || view[0].GetString("title") != "first" {
		t.Fatal("view mismatch")
	}
	for _, name := range []string{"ranked", "dependent"} {
		list, err := app.FindAllRecords(name)
		check(t, err)
		if len(list) != 2 {
			t.Fatalf("incorrect row count in %s", name)
		}
		for _, row := range list {
			found, err := app.FindRecordById(name, row.Id)
			check(t, err)
			want := map[string]string{"1": "first", "2": "second"}[row.Id]
			if want == "" || found.GetString("displayName") != want || row.GetString("displayName") != want {
				t.Fatalf("incorrect %s projection for %q", name, row.Id)
			}
		}
	}

	fsys, err := app.NewFilesystem()
	check(t, err)
	defer fsys.Close()
	files := append([]string{r.GetString("cover")}, r.GetStringSlice("photos")...)
	if len(files) != 3 {
		t.Fatal("missing files")
	}
	for i, f := range files {
		key := r.BaseFilesPath() + "/" + f
		reader, err := fsys.GetReader(key)
		check(t, err)
		data, err := io.ReadAll(reader)
		reader.Close()
		check(t, err)
		if string(data) != []string{"cover", "a", "b"}[i] {
			t.Fatal("storage mismatch")
		}
		fmt.Fprint(h, key)
	}
	var count int
	check(t, app.DB().NewQuery("SELECT count(*) FROM (SELECT DISTINCT * FROM articles) a").Row(&count))
	if count != 2 {
		t.Fatal("DISTINCT failed")
	}
	if logs {
		log, err := app.FindLogById(logID)
		check(t, err)
		if log.Message != "ready" || log.Level != 4 || log.Data["attr"] != "ok" || log.Data["literal"] != `\u0000` {
			t.Fatalf("invalid log: %q %v", log.Message, log.Data)
		}
	} else {
		check(t, app.AuxDB().NewQuery("SELECT count(*) FROM _logs").Row(&count))
		if count != 0 {
			t.Fatal("unexpected logs")
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}
