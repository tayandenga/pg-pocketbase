package pgpb

import (
	"encoding/json"
	"testing"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
)

// TestFieldSingleMultipleChange switches a select field from single to
// multiple and back, which makes PocketBase rewrite the stored values with
// an UPDATE built for each database (collection_record_table_sync).
func TestFieldSingleMultipleChange(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	suffix := randomSuffix()
	dataDB := "pgpb_multi_" + suffix
	auxDB := "pgpb_multi_aux_" + suffix

	app := NewWithPostgres(pgURL, WithDataDBName(dataDB), WithAuxDBName(auxDB),
		WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir()}))
	if err := app.Bootstrap(); err != nil {
		t.Fatalf("Bootstrap failed: %v", err)
	}
	defer func() {
		shutdownTestApp(app)
		dropTestDB(t, pgURL, dataDB)
		dropTestDB(t, pgURL, auxDB)
	}()

	col := core.NewBaseCollection("notes")
	col.Fields.Add(
		&core.TextField{Name: "title"},
		&core.SelectField{Name: "kind", MaxSelect: 1, Values: []string{"a", "b", "c"}},
	)
	if err := app.Save(col); err != nil {
		t.Fatalf("save collection: %v", err)
	}

	for title, kind := range map[string]string{"empty": "", "one": "a"} {
		r := core.NewRecord(col)
		r.Set("title", title)
		r.Set("kind", kind)
		if err := app.Save(r); err != nil {
			t.Fatalf("save record: %v", err)
		}
	}

	rawKinds := func() map[string]string {
		rows := []struct {
			Title string `db:"title"`
			Kind  string `db:"kind"`
		}{}
		err := app.DB().NewQuery("SELECT title, kind::text AS kind FROM notes").All(&rows)
		if err != nil {
			t.Fatalf("read rows: %v", err)
		}
		out := map[string]string{}
		for _, r := range rows {
			out[r.Title] = r.Kind
		}
		return out
	}

	// single -> multiple
	col.Fields.GetByName("kind").(*core.SelectField).MaxSelect = 3
	if err := app.Save(col); err != nil {
		t.Fatalf("single -> multiple: %v", err)
	}
	kinds := rawKinds()
	for title, want := range map[string][]string{"empty": {}, "one": {"a"}} {
		var got []string
		if err := json.Unmarshal([]byte(kinds[title]), &got); err != nil {
			t.Fatalf("%s: stored value %q is not a json array: %v", title, kinds[title], err)
		}
		if len(got) != len(want) || (len(want) == 1 && got[0] != want[0]) {
			t.Fatalf("%s: expected %v, got %v", title, want, got)
		}
	}

	r := core.NewRecord(col)
	r.Set("title", "two")
	r.Set("kind", []string{"a", "b"})
	if err := app.Save(r); err != nil {
		t.Fatalf("save multiple record: %v", err)
	}

	// multiple -> single keeps the last element
	col.Fields.GetByName("kind").(*core.SelectField).MaxSelect = 1
	if err := app.Save(col); err != nil {
		t.Fatalf("multiple -> single: %v", err)
	}
	kinds = rawKinds()
	for title, want := range map[string]string{"empty": "", "one": "a", "two": "b"} {
		if kinds[title] != want {
			t.Fatalf("%s: expected %q, got %q", title, want, kinds[title])
		}
	}
}
