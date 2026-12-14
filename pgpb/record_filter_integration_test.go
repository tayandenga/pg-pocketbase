package pgpb

import (
	"testing"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
)

// TestRecordFilterJoinsWithoutCondition covers the resolver joins that carry no
// ON condition (@collection.*, json_each for multi-value fields and the
// multi-match subqueries). SQLite accepts LEFT JOIN without ON, PostgreSQL
// rejects it with a syntax error. The same test pins the case-insensitive ~ operator
// (SQLite LIKE ignores ASCII case, PostgreSQL LIKE does not).
func TestRecordFilterJoinsWithoutCondition(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	suffix := randomSuffix()
	dataDB := "pgpb_filter_" + suffix
	auxDB := "pgpb_filter_aux_" + suffix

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

	cats := core.NewBaseCollection("cats")
	cats.ListRule = new(string)
	cats.Fields.Add(&core.TextField{Name: "name"})
	if err := app.Save(cats); err != nil {
		t.Fatalf("save cats: %v", err)
	}

	posts := core.NewBaseCollection("posts")
	posts.Fields.Add(
		&core.TextField{Name: "title"},
		&core.SelectField{Name: "tags", MaxSelect: 3, Values: []string{"a", "b", "c"}},
		&core.RelationField{Name: "category", CollectionId: cats.Id, MaxSelect: 1},
		&core.RelationField{Name: "related", CollectionId: cats.Id, MaxSelect: 5},
	)
	if err := app.Save(posts); err != nil {
		t.Fatalf("save posts: %v", err)
	}

	catIds := map[string]string{}
	for _, name := range []string{"Dogs", "Birds"} {
		r := core.NewRecord(cats)
		r.Set("name", name)
		if err := app.Save(r); err != nil {
			t.Fatalf("save cat: %v", err)
		}
		catIds[name] = r.Id
	}

	seed := []struct {
		title    string
		tags     []string
		category string
		related  []string
	}{
		{"one", []string{"a", "b"}, "Dogs", []string{"Dogs", "Birds"}},
		{"two", []string{"c"}, "Birds", []string{"Birds"}},
		{"three", []string{"a"}, "", []string{"Dogs"}},
	}
	for _, s := range seed {
		r := core.NewRecord(posts)
		r.Set("title", s.title)
		r.Set("tags", s.tags)
		r.Set("category", catIds[s.category])
		related := []string{}
		for _, name := range s.related {
			related = append(related, catIds[name])
		}
		r.Set("related", related)
		if err := app.Save(r); err != nil {
			t.Fatalf("save post: %v", err)
		}
	}

	cases := []struct {
		filter string
		want   int
	}{
		{`@collection.cats.name ?= category.name`, 2},
		{`tags:each = "c"`, 1},
		{`related.name ?= "Birds"`, 2},
		{`related.name = "Birds"`, 1},
		{`tags ~ "b"`, 1},
		{`tags:length = 2`, 1},
		{`title ~ "ONE"`, 1},
		{`title !~ "ONE"`, 2},
		{`category.name ~ "dog"`, 1},
	}
	for _, c := range cases {
		t.Run(c.filter, func(t *testing.T) {
			records, err := app.FindRecordsByFilter(posts, c.filter, "title", 0, 0)
			if err != nil {
				t.Fatalf("filter failed: %v", err)
			}
			if len(records) != c.want {
				t.Fatalf("expected %d records, got %d", c.want, len(records))
			}
		})
	}
}
