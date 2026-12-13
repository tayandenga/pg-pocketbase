//go:build !postgres

package migrations

import (
	"path/filepath"
	"testing"

	"github.com/pocketbase/pocketbase/core"
)

func TestSQLiteNormalizationIndexesExcludeAutoConstraints(t *testing.T) {
	db, err := core.DefaultDBConnect(filepath.Join(t.TempDir(), "indexes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, sql := range []string{
		"CREATE TABLE source (id integer PRIMARY KEY, value text UNIQUE)",
		"CREATE INDEX external_index ON source (value)",
	} {
		if _, err := db.NewQuery(sql).Execute(); err != nil {
			t.Fatal(err)
		}
	}
	indexes, err := normalizationIndexes(db, "source")
	if err != nil || len(indexes) != 1 || indexes[0].Name != "external_index" {
		t.Fatalf("SQLite explicit index baseline changed: indexes=%v err=%v", indexes, err)
	}
	if !normalizationIndexMatches("EXTERNAL_INDEX", indexes[0].Name) {
		t.Fatal("SQLite case-insensitive index identity changed")
	}
}
