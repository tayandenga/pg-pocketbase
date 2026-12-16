package pgbackup

import (
	"strings"
	"testing"
)

func TestPortableSQL(t *testing.T) {
	for in, want := range map[string]string{
		`SELECT 'a'';b' AS "x;y";`:                            `SELECT 'a'';b' AS "x;y"`,
		"SELECT `semi;colon` FROM `items` WHERE title != ';'": `SELECT "semi;colon" FROM "items" WHERE title != ';'`,
		"SELECT /* '; */ 1 -- ';\n;":                          "SELECT /* '; */ 1 -- ';\n",
		"SELECT 1; -- end;":                                   "SELECT 1 -- end;",
	} {
		got, err := portableSQL(in)
		check(t, err)
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	for _, in := range []string{
		"SELECT 1; SELECT 2", "SELECT ';'; /* ; */ SELECT 2", "SELECT 1; -- ;\n SELECT 2",
		"SELECT 1 /* ; */; SELECT 2", "SELECT 'unclosed", "SELECT 1 /*", "SELECT 1\x00",
	} {
		if _, err := portableSQL(in); err == nil {
			t.Errorf("accepted %q", in)
		}
	}
}

func TestIdentifierBytes(t *testing.T) {
	c := converter{toPG: true, maxIdentifierLength: 63}
	check(t, c.checkIdentifier(strings.Repeat("x", 63)))
	if err := c.checkIdentifier(strings.Repeat("é", 32)); err == nil {
		t.Fatal("accepted a 64-byte identifier")
	}
	if _, err := c.normalizeIndexes("items", `["CREATE INDEX `+strings.Repeat("x", 64)+` ON items (title)"]`); err == nil {
		t.Fatal("accepted a 64-byte index name")
	}
}

func TestShortenJSONNumbers(t *testing.T) {
	raw := `{"0.000000001":[-0.000000001,10000000,1.2300,0.000,12345678901234567890123456789000000000,"1.2300",1e-8]}`
	want := `{"0.000000001":[-1e-9,1e7,1.23,0,12345678901234567890123456789e9,"1.2300",1e-8]}`
	got, err := shortenJSONNumbers(raw)
	check(t, err)
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestQuoteMixedIdentifiers(t *testing.T) {
	mixed := map[string]string{"displayname": "displayName"}
	for in, want := range map[string]string{
		`SELECT id, displayName AS label FROM ranked WHERE displayName != 'displayName'`: `SELECT id, "displayName" AS label FROM ranked WHERE "displayName" != 'displayName'`,
		`SELECT ranked.displayName, title AS displayName FROM ranked`:                     `SELECT ranked."displayName", title AS displayName FROM ranked`,
		`SELECT displayName(id) FROM displayName -- displayName`:                          `SELECT displayName(id) FROM displayName -- displayName`,
	} {
		if got := quoteMixedIdentifiers(in, mixed); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestSQLiteJSONNumber(t *testing.T) {
	if got := sqliteJSONNumber("3456", 0); got != int64(3456) {
		t.Fatalf("expected int64(3456), got %T %v", got, got)
	}
	if got := sqliteJSONNumber("3.14", 0); got != float64(3.14) {
		t.Fatalf("expected float64(3.14), got %T %v", got, got)
	}
	if got := sqliteJSONNumber("9e10", 4); got != float64(9e10) {
		t.Fatalf("expected float64(9e10), got %T %v", got, got)
	}
	if got, ok := sqliteJSONNumber(exactNumber, 0).([]byte); !ok || string(got) != exactNumber {
		t.Fatalf("expected exact bytes for large integer, got %T %v", got, got)
	}
}
