package pgpb

import (
	"fmt"
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
)

// TestRequestBodyEachInRules evaluates @request.body.<field>:each rules on
// PostgreSQL and compares the outcomes with SQLite's for the same rules and
// bodies (columns per body: != 'z', ?= 'a', = 'a').
func TestRequestBodyEachInRules(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	suffix := randomSuffix()
	dataDB, auxDB := "pgpb_bodyeach_"+suffix, "pgpb_bodyeach_aux_"+suffix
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

	// produced by the same function on SQLite (upstream PocketBase)
	want := `sel_single: missing=100 null=100 string-a=111 string-z=000 empty=100 array-ab=111 array-az=111
sel_multi: missing=100 null=100 string-a=111 string-z=000 empty=100 array-ab=110 array-az=010
rel_single: missing=100 null=100 string-a=111 string-z=000 empty=100 array-ab=111 array-az=111
rel_multi: missing=100 null=100 string-a=111 string-z=000 empty=100 array-ab=110 array-az=010
file_single: missing=100 null=100 string-a=111 string-z=000 empty=100 array-ab=111 array-az=111
file_multi: missing=100 null=100 string-a=111 string-z=000 empty=100 array-ab=110 array-az=010
`
	if got := bodyEachMatrix(t, app); got != want {
		t.Fatalf("outcomes differ from SQLite (E = error)\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// bodyEachMatrix evaluates "@request.body.<field>:each" rules for every
// multi-valued field type (select, relation, file; single and multiple)
// against every body shape (missing, null, a string, arrays) and returns
// one line per field: the outcome of each rule for each body.
func bodyEachMatrix(t *testing.T, app core.App) string {
	t.Helper()

	target := core.NewBaseCollection("each_target")
	if err := app.Save(target); err != nil {
		t.Fatal(err)
	}
	c := core.NewBaseCollection("each_body")
	c.Fields.Add(
		&core.SelectField{Name: "sel_single", MaxSelect: 1, Values: []string{"a", "b", "z"}},
		&core.SelectField{Name: "sel_multi", MaxSelect: 3, Values: []string{"a", "b", "z"}},
		&core.RelationField{Name: "rel_single", CollectionId: target.Id, MaxSelect: 1},
		&core.RelationField{Name: "rel_multi", CollectionId: target.Id, MaxSelect: 3},
		&core.FileField{Name: "file_single", MaxSelect: 1, MaxSize: 1000},
		&core.FileField{Name: "file_multi", MaxSelect: 3, MaxSize: 1000},
	)
	if err := app.Save(c); err != nil {
		t.Fatal(err)
	}
	record := core.NewRecord(c)
	if err := app.Save(record); err != nil {
		t.Fatal(err)
	}

	bodies := []struct {
		name  string
		value any
		set   bool
	}{
		{"missing", nil, false},
		{"null", nil, true},
		{"string-a", "a", true},
		{"string-z", "z", true},
		{"empty", []any{}, true},
		{"array-ab", []any{"a", "b"}, true},
		{"array-az", []any{"a", "z"}, true},
	}
	rules := []string{
		"@request.body.%s:each != 'z'",
		"@request.body.%s:each ?= 'a'",
		"@request.body.%s:each = 'a'",
	}

	var out strings.Builder
	for _, field := range []string{"sel_single", "sel_multi", "rel_single", "rel_multi", "file_single", "file_multi"} {
		out.WriteString(field + ":")
		for _, b := range bodies {
			out.WriteString(" " + b.name + "=")
			for _, rule := range rules {
				body := map[string]any{}
				if b.set {
					body[field] = b.value
				}
				rule := fmt.Sprintf(rule, field)
				ok, err := app.CanAccessRecord(record, &core.RequestInfo{Body: body}, &rule)
				switch {
				case err != nil:
					out.WriteString("E")
					t.Logf("%s %s %s: %v", field, b.name, rule, err)
				case ok:
					out.WriteString("1")
				default:
					out.WriteString("0")
				}
			}
		}
		out.WriteString("\n")
	}
	return out.String()
}
