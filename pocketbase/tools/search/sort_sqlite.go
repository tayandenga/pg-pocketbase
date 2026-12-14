//go:build !postgres

package search

import "fmt"

// rowidSortBuildExpr is the sort expression for @rowid in SQLite.
func rowidSortBuildExpr(fieldResolver FieldResolver, direction string) string {
	return fmt.Sprintf("[[_rowid_]] %s", direction)
}
