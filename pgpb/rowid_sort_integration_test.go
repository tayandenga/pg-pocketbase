package pgpb

import (
	"slices"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
)

// TestRowidSortFollowsInsertionOrder: the dashboard lists records with the
// default sort "-@rowid", which on SQLite is newest first. Records are
// inserted in the reverse order of their ids, so an id sort cannot pass.
func TestRowidSortFollowsInsertionOrder(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	suffix := randomSuffix()
	dataDB, auxDB := "pgpb_rowid_"+suffix, "pgpb_rowid_aux_"+suffix
	app := NewWithPostgres(pgURL, WithDataDBName(dataDB), WithAuxDBName(auxDB),
		WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir()}))
	if err := app.Bootstrap(); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	defer func() {
		shutdownTestApp(app)
		dropTestDB(t, pgURL, dataDB)
		dropTestDB(t, pgURL, auxDB)
	}()

	owners := core.NewBaseCollection("owners")
	owners.Fields.Add(&core.TextField{Name: "name"})
	if err := app.Save(owners); err != nil {
		t.Fatal(err)
	}
	owner := core.NewRecord(owners)
	owner.Set("name", "o")
	if err := app.Save(owner); err != nil {
		t.Fatal(err)
	}

	items := core.NewBaseCollection("items")
	items.Fields.Add(
		&core.TextField{Name: "title"},
		&core.RelationField{Name: "owner", CollectionId: owners.Id, MaxSelect: 1},
		&core.AutodateField{Name: "created", OnCreate: true},
	)
	if err := app.Save(items); err != nil {
		t.Fatal(err)
	}

	// a collection without "created"
	bare := core.NewBaseCollection("bare")
	bare.Fields.Add(&core.TextField{Name: "title"})
	if err := app.Save(bare); err != nil {
		t.Fatal(err)
	}

	inserted := []string{}
	for _, id := range []string{"zzzzzzzzzzzzzz1", "mmmmmmmmmmmmmm2", "aaaaaaaaaaaaaa3"} {
		for _, c := range []*core.Collection{items, bare} {
			r := core.NewRecord(c)
			r.Id = id
			r.Set("title", id)
			if c == items {
				r.Set("owner", owner.Id)
			}
			if err := app.Save(r); err != nil {
				t.Fatal(err)
			}
		}
		inserted = append(inserted, id)
		time.Sleep(5 * time.Millisecond) // distinct created values
	}
	newestFirst := slices.Clone(inserted)
	slices.Reverse(newestFirst)

	ids := func(records []*core.Record) []string {
		out := []string{}
		for _, r := range records {
			out = append(out, r.Id)
		}
		return out
	}

	for _, s := range []struct {
		name, filter, sort string
		want               []string
	}{
		{"-@rowid", "", "-@rowid", newestFirst},
		{"@rowid", "", "@rowid", inserted},
		{"-@rowid with a join", "owner.name = 'o'", "-@rowid", newestFirst},
		{"-@rowid then a relation", "owner.name = 'o'", "-@rowid,owner.name", newestFirst},
	} {
		t.Run(s.name, func(t *testing.T) {
			records, err := app.FindRecordsByFilter(items, s.filter, s.sort, 10, 0)
			if err != nil {
				t.Fatal(err)
			}
			if got := ids(records); !slices.Equal(got, s.want) {
				t.Fatalf("order %v, want %v", got, s.want)
			}
		})
	}

	t.Run("collection without created", func(t *testing.T) {
		records, err := app.FindRecordsByFilter(bare, "", "-@rowid", 10, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(records) != 3 {
			t.Fatalf("got %d records", len(records))
		}
	})
}
