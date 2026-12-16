//go:build postgres

package search

import (
	"fmt"
	"strings"

	"github.com/ganigeorgiev/fexpr"
)

// Only top-level commas separate sort fields. The scanner validates the
// function and arguments before they can become a sort expression.
func splitSortFields(s string) []string {
	var fields []string
	start, depth := 0, 0
	for i, ch := range s {
		switch ch {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				fields = append(fields, s[start:i])
				start = i + 1
			}
		}
	}
	return append(fields, s[start:])
}

func resolveSortField(r FieldResolver, name string) (*ResolverResult, error) {
	if !strings.HasPrefix(name, "geoDistance(") {
		return r.Resolve(name)
	}
	s := fexpr.NewScanner([]byte(name))
	token, err := s.Scan()
	if err != nil || token.Type != fexpr.TokenFunction || token.Literal != "geoDistance" {
		return nil, fmt.Errorf("invalid distance sort")
	}
	if next, err := s.Scan(); err != nil || next.Type != fexpr.TokenEOF {
		return nil, fmt.Errorf("invalid distance sort")
	}
	return resolveToken(token, r)
}

// rowidSortBuildExpr is the sort expression for @rowid in PostgreSQL, which
// has no implicit insertion-ordered rowid (ctid changes on every UPDATE).
//
// When the collection has a "created" field the rows are sorted by it, with
// the id as tie-break: the closest stable equivalent of insertion order, and
// what the dashboard's default "-@rowid" sort means. Otherwise (views,
// collections without "created") by the id alone, which for random ids is an
// arbitrary but stable order.
func rowidSortBuildExpr(fieldResolver FieldResolver, direction string) string {
	created, ok := plainColumn(fieldResolver, "created")
	if !ok {
		return "[[id]] " + direction
	}
	id, ok := plainColumn(fieldResolver, "id")
	if !ok {
		return created + " " + direction
	}
	return created + " " + direction + ", " + id + " " + direction
}

// plainColumn resolves name to a column identifier, if it is one.
func plainColumn(fieldResolver FieldResolver, name string) (string, bool) {
	r, err := fieldResolver.Resolve(name)
	if err != nil || r == nil || r.Identifier == "" || len(r.Params) > 0 || r.MultiMatchSubQuery != nil || r.AfterBuild != nil {
		return "", false
	}
	return r.Identifier, true
}
