//go:build !postgres

package search

import (
	"fmt"
	"strings"
)

func splitSortFields(s string) []string { return strings.Split(s, ",") }

func resolveSortField(r FieldResolver, name string) (*ResolverResult, error) {
	return r.Resolve(name)
}

// rowidSortBuildExpr is the sort expression for @rowid in SQLite.
func rowidSortBuildExpr(fieldResolver FieldResolver, direction string) string {
	return fmt.Sprintf("[[_rowid_]] %s", direction)
}
