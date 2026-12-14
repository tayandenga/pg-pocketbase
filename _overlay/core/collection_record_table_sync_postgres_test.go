//go:build postgres

package core

import (
	"regexp"
	"testing"
)

// PostgreSQL does not define the evaluation order of the operands of AND,
// so a validity check ANDed with a cast may run the cast on invalid JSON.
var andThenJSONCast = regexp.MustCompile(`(?i)\bAND\s+jsonb?_typeof\(`)

func TestPostgresConversionSQLDoesNotRelyOnAndOrder(t *testing.T) {
	for name, sql := range map[string]string{
		"singleToMultiple": singleToMultipleSQL("t", "c", "old"),
		"multipleToSingle": multipleToSingleSQL("t", "c", "old"),
	} {
		if andThenJSONCast.MatchString(sql) {
			t.Errorf("%s guards a JSON cast with AND:\n%s", name, sql)
		}
	}
}
