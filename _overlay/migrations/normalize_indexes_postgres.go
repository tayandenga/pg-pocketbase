//go:build postgres

package migrations

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/pocketbase/dbx"
)

// pg_get_indexdef quotes mixed-case identifiers and omits default options.
// Accept only plain btree keys whose semantics PB's portable model preserves.
// Complex external indexes require an explicit upgrade plan, never a lossy rewrite.
const normalizationIdentifier = `(?:"[A-Za-z_][A-Za-z0-9_$]*"|[a-z_][a-z0-9_$]*)`

// PocketBase's portable index parser splits names at whitespace. The
// catalog query already pins the schema, so omit a quoted qualifier even
// when it contains spaces, dots or escaped quotes. Keep the restrictions
// on actual table names, index names, columns and expressions unchanged.
var quotedIndexSchema = regexp.MustCompile(`^(CREATE (?:UNIQUE )?INDEX ` + normalizationIdentifier + ` ON )"(?:[^"]|"")*"\.`)

var normalizationBtreePattern = regexp.MustCompile(`^CREATE (UNIQUE )?INDEX ` + normalizationIdentifier + ` ON (` + normalizationIdentifier + `\.)?` + normalizationIdentifier + ` USING btree \(` + normalizationIdentifier + `( DESC)?(, ` + normalizationIdentifier + `( DESC)?)*\)( WHERE .+)?$`)

func normalizationIndexMatches(stored, catalog string) bool {
	return stored == catalog
}

func normalizationIndexSQL(index normalizationIndex) (string, error) {
	// Only already modeled partial indexes may use their authoritative PB
	// definition; the portable parser cannot reliably parse PG predicates.
	if strings.Contains(index.SQL, " WHERE ") {
		return "", fmt.Errorf("cannot normalize external partial PostgreSQL index %q", index.Name)
	}
	return index.SQL, nil
}

func normalizationIndexes(db dbx.Builder, table string) ([]normalizationIndex, error) {
	indexes := []normalizationIndex{}
	err := db.NewQuery(`
		SELECT idx.relname AS name, pg_get_indexdef(i.indexrelid) AS sql
		FROM pg_index i
		JOIN pg_class idx ON idx.oid = i.indexrelid
		JOIN pg_class tbl ON tbl.oid = i.indrelid
		JOIN pg_namespace ns ON ns.oid = tbl.relnamespace
		WHERE ns.nspname = current_schema() AND tbl.relname = {:table}
		  AND NOT i.indisprimary
		  AND NOT EXISTS (SELECT 1 FROM pg_constraint c WHERE c.conindid = i.indexrelid)
		ORDER BY idx.relname
	`).Bind(dbx.Params{"table": table}).All(&indexes)
	if err != nil {
		return nil, err
	}
	for i := range indexes {
		indexes[i].SQL = quotedIndexSchema.ReplaceAllString(indexes[i].SQL, "$1")
		// PB's portable index model has no access-method field. Preserve the
		// btree default; reject unsupported methods before any index mutation.
		if !strings.Contains(indexes[i].SQL, " USING btree ") {
			return nil, fmt.Errorf("cannot normalize non-btree PostgreSQL index %q", indexes[i].Name)
		}
		if !normalizationBtreePattern.MatchString(indexes[i].SQL) {
			return nil, fmt.Errorf("cannot normalize unsupported PostgreSQL index definition %q", indexes[i].Name)
		}
		indexes[i].SQL = strings.Replace(indexes[i].SQL, " USING btree ", " ", 1)
	}
	return indexes, nil
}
