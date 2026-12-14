//go:build !postgres

package migrations

import (
	"strings"

	"github.com/pocketbase/dbx"
)

func normalizationIndexMatches(stored, catalog string) bool {
	return strings.EqualFold(stored, catalog)
}

func normalizationIndexSQL(index normalizationIndex) (string, error) {
	return index.SQL, nil
}

func normalizationIndexes(db dbx.Builder, table string) ([]normalizationIndex, error) {
	indexes := []normalizationIndex{}
	err := db.Select("name", "sql").From("sqlite_master").
		AndWhere(dbx.HashExp{"type": "index", "tbl_name": table}).
		AndWhere(dbx.NewExp("sql IS NOT NULL AND name NOT LIKE 'sqlite_autoindex_%'")).All(&indexes)
	return indexes, err
}
