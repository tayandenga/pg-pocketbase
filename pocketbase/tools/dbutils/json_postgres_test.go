//go:build postgres

package dbutils

import (
	"regexp"
	"testing"
)

// Keeps the validity check in its own CASE branch (see JSONEach for what
// that does and does not protect against).
var andThenJSONCast = regexp.MustCompile(`(?i)\bAND\s+jsonb?_typeof\(`)

func TestPostgresJSONExpressionsDoNotRelyOnAndOrder(t *testing.T) {
	for name, sql := range map[string]string{
		"JSONEach":        JSONEach("c"),
		"JSONArrayLength": JSONArrayLength("c"),
	} {
		if andThenJSONCast.MatchString(sql) {
			t.Errorf("%s guards a JSON cast with AND:\n%s", name, sql)
		}
	}
}
