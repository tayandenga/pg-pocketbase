package pgpb

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
)

// TestSortOnJoinedQueries sorts list requests whose query carries joins
// (and so DISTINCT): by a relation field, by a multi-relation field and at
// random, combined with relation filters, @collection, :each, a list rule
// that references a relation, a view collection and pagination with and
// without skipTotal. PostgreSQL rejects ORDER BY expressions that are not
// in the select list of a DISTINCT query (42P10). The expected orders are
// the ones SQLite returns for the same data, except the last scenario: for
// a multiple relation whose stored ids are not in name order SQLite sorts
// by the first stored id and PostgreSQL by the lowest name.
func TestSortOnJoinedQueries(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	suffix := randomSuffix()
	dataDB, auxDB := "pgpb_sortjoin_"+suffix, "pgpb_sortjoin_aux_"+suffix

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

	seedSortFixture(t, app)

	r, err := newTestRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	mux, err := r.BuildMux()
	if err != nil {
		t.Fatal(err)
	}

	type listResult struct {
		Page       int `json:"page"`
		TotalItems int `json:"totalItems"`
		Items      []struct {
			Title string `json:"title"`
		} `json:"items"`
	}
	superuser := core.NewRecord(mustCollection(t, app, core.CollectionNameSuperusers))
	superuser.SetEmail("sort@example.com")
	superuser.SetPassword("1234567890")
	if err := app.Save(superuser); err != nil {
		t.Fatal(err)
	}
	superToken, err := superuser.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}

	list := func(t *testing.T, collection string, params url.Values, asSuperuser bool) (listResult, []string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/collections/"+collection+"/records?"+params.Encode(), nil)
		if asSuperuser {
			req.Header.Set("Authorization", superToken)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		var res listResult
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		titles := []string{}
		for _, it := range res.Items {
			titles = append(titles, it.Title)
		}
		return res, titles
	}

	scenarios := []struct {
		name       string
		collection string
		params     url.Values
		want       []string // nil: any order of wantSet
		wantSet    []string
		wantTotal  int
		superuser  bool
	}{
		{"relation field (list rule join)", "posts", url.Values{"sort": {"author.name"}}, []string{"two", "three", "one"}, nil, 3, false},
		{"relation field desc", "posts", url.Values{"sort": {"-author.name"}}, []string{"one", "three", "two"}, nil, 3, false},
		{"multi relation field", "posts", url.Values{"sort": {"tags.name"}}, []string{"two", "one", "three"}, nil, 3, false},
		{"multi relation field desc", "posts", url.Values{"sort": {"-tags.name,title"}}, []string{"three", "one", "two"}, nil, 3, false},
		{"relation filter", "posts", url.Values{"sort": {"author.name"}, "filter": {"tags.name ?= 'a' || tags.name ?= 'e'"}}, []string{"two", "three"}, nil, 2, false},
		{"@collection", "posts", url.Values{"sort": {"-author.name"}, "filter": {"@collection.authors.name ?= author.name"}}, []string{"one", "three", "two"}, nil, 3, true},
		{":each", "posts", url.Values{"sort": {"author.name"}, "filter": {"labels:each = 'x'"}}, []string{"three", "one"}, nil, 2, false},
		{"mixed base and relation sort", "posts", url.Values{"sort": {"-rank,author.name"}}, []string{"two", "three", "one"}, nil, 3, false},
		{"random", "posts", url.Values{"sort": {"@random"}, "filter": {"tags.name != ''"}}, nil, []string{"one", "two", "three"}, 3, false},
		{"random with relation sort", "posts", url.Values{"sort": {"@random,author.name"}}, nil, []string{"one", "two", "three"}, 3, false},
		{"page 2", "posts", url.Values{"sort": {"author.name"}, "perPage": {"1"}, "page": {"2"}}, []string{"three"}, nil, 3, false},
		{"page 2 skipTotal", "posts", url.Values{"sort": {"author.name"}, "perPage": {"1"}, "page": {"2"}, "skipTotal": {"1"}}, []string{"three"}, nil, -1, false},
		{"view, relation field", "posts_view", url.Values{"sort": {"author.name"}, "filter": {"author.name != ''"}}, []string{"two", "three", "one"}, nil, 3, false},
		{"view, multi relation field", "posts_view", url.Values{"sort": {"tags.name"}, "filter": {"author.name != ''"}}, []string{"two", "one", "three"}, nil, 3, false},
		{"view, relation field desc, page 1", "posts_view", url.Values{"sort": {"-author.name"}, "filter": {"author.name != ''"}, "perPage": {"2"}}, []string{"one", "three"}, nil, 3, false},
		// "four" has no author and no tags, and only a superuser passes the
		// list rule for it: SQLite puts a missing related value first
		// ascending and last descending. ("five" is left out here, see the
		// last scenario.)
		{"missing relation", "posts", url.Values{"filter": {"title != 'five'"}, "sort": {"author.name"}}, []string{"four", "two", "three", "one"}, nil, 4, true},
		{"missing relation desc", "posts", url.Values{"filter": {"title != 'five'"}, "sort": {"-author.name"}}, []string{"one", "three", "two", "four"}, nil, 4, true},
		{"missing multi relation", "posts", url.Values{"filter": {"title != 'five'"}, "sort": {"tags.name,title"}}, []string{"four", "two", "one", "three"}, nil, 4, true},
		{"missing multi relation desc", "posts", url.Values{"filter": {"title != 'five'"}, "sort": {"-tags.name,title"}}, []string{"three", "one", "two", "four"}, nil, 4, true},
		{"missing relation, :each", "posts", url.Values{"sort": {"author.name"}, "filter": {"labels:each != 'z' && title != 'five'"}}, []string{"four", "two", "three", "one"}, nil, 4, true},
		{"missing relation desc, :each", "posts", url.Values{"sort": {"-author.name"}, "filter": {"labels:each != 'z' && title != 'five'"}}, []string{"one", "three", "two", "four"}, nil, 4, true},
		{"missing relation, page 1", "posts", url.Values{"filter": {"title != 'five'"}, "sort": {"author.name"}, "perPage": {"1"}}, []string{"four"}, nil, 4, true},
		// "five" stores its tags as [d, b]. PostgreSQL sorts it by the lowest
		// name (b); SQLite takes the first stored id (d) and returns
		// two, one, five, three.
		{"multi relation stored out of name order", "posts", url.Values{"sort": {"tags.name,title"}, "filter": {"author.name != '' || title = 'five'"}}, []string{"two", "five", "one", "three"}, nil, 4, true},
	}

	for _, s := range scenarios {
		t.Run(s.name, func(t *testing.T) {
			res, titles := list(t, s.collection, s.params, s.superuser)
			if s.want != nil && !slices.Equal(titles, s.want) {
				t.Fatalf("order %v, want %v", titles, s.want)
			}
			if s.wantSet != nil {
				got := slices.Clone(titles)
				slices.Sort(got)
				want := slices.Clone(s.wantSet)
				slices.Sort(want)
				if !slices.Equal(got, want) {
					t.Fatalf("items %v, want %v", titles, s.wantSet)
				}
			}
			if res.TotalItems != s.wantTotal {
				t.Fatalf("totalItems %d, want %d", res.TotalItems, s.wantTotal)
			}
		})
	}
}

func mustCollection(t *testing.T, app core.App, name string) *core.Collection {
	t.Helper()
	c, err := app.FindCollectionByNameOrId(name)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// seedSortFixture: three authors, five tags, four posts whose list rule
// joins the author relation (the fourth has no author and no tags, the
// fifth no author and its tags stored out of name order; only a superuser
// lists those two), and a view over the posts.
func seedSortFixture(t *testing.T, app core.App) {
	t.Helper()
	save := func(m core.Model) {
		t.Helper()
		if err := app.Save(m); err != nil {
			t.Fatalf("save: %v", err)
		}
	}

	public := ""
	authors := core.NewBaseCollection("authors")
	authors.ListRule = &public
	authors.ViewRule = &public
	authors.Fields.Add(&core.TextField{Name: "name"})
	save(authors)

	tags := core.NewBaseCollection("tags")
	tags.ListRule = &public
	tags.ViewRule = &public
	tags.Fields.Add(&core.TextField{Name: "name"})
	save(tags)

	listRule := "author.name != ''"
	posts := core.NewBaseCollection("posts")
	posts.ListRule = &listRule
	posts.Fields.Add(
		&core.TextField{Name: "title"},
		&core.NumberField{Name: "rank"},
		&core.RelationField{Name: "author", CollectionId: authors.Id, MaxSelect: 1},
		&core.RelationField{Name: "tags", CollectionId: tags.Id, MaxSelect: 5},
		&core.SelectField{Name: "labels", MaxSelect: 2, Values: []string{"x", "y"}},
	)
	save(posts)

	ids := map[string]string{}
	for _, name := range []string{"Zed", "Amy", "Bob"} {
		r := core.NewRecord(authors)
		r.Set("name", name)
		save(r)
		ids[name] = r.Id
	}
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		r := core.NewRecord(tags)
		r.Set("name", name)
		save(r)
		ids["tag_"+name] = r.Id
	}
	for _, p := range []struct {
		title, author string
		rank          int
		tags, labels  []string
	}{
		{"one", "Zed", 1, []string{"c", "d"}, []string{"x"}},
		{"two", "Amy", 2, []string{"a", "b"}, []string{"x", "y"}},
		{"three", "Bob", 2, []string{"e"}, []string{"x"}},
		{"four", "", 3, nil, nil},
		{"five", "", 4, []string{"d", "b"}, nil},
	} {
		r := core.NewRecord(posts)
		r.Set("title", p.title)
		r.Set("rank", p.rank)
		if p.author != "" {
			r.Set("author", ids[p.author])
		}
		tagIds := []string{}
		for _, tag := range p.tags {
			tagIds = append(tagIds, ids["tag_"+tag])
		}
		r.Set("tags", tagIds)
		r.Set("labels", p.labels)
		save(r)
	}

	view := core.NewViewCollection("posts_view")
	view.ListRule = &public
	view.ViewQuery = "SELECT p.id, p.title, p.author, p.labels, p.tags FROM posts p"
	save(view)

	if strings.TrimSpace(view.Fields.GetByName("author").Type()) != core.FieldTypeRelation {
		t.Fatalf("view field author is %s, want a relation", view.Fields.GetByName("author").Type())
	}
}
