//go:build postgres

package core

import (
	"regexp"
	"testing"
)

// Keeps the validity check in its own CASE branch (see dbutils.JSONEach for
// what that does and does not protect against).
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
