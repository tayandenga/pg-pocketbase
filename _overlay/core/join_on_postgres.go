//go:build postgres

package core

import "github.com/pocketbase/dbx"

// joinOnClause returns the ON expression of a resolver join.
//
// @collection.* and json_each joins have no condition. SQLite accepts a
// LEFT JOIN without ON, PostgreSQL does not, so a missing condition becomes
// ON TRUE (the same cross join).
func joinOnClause(on dbx.Expression) dbx.Expression {
	if on == nil {
		return dbx.NewExp("TRUE")
	}
	return on
}
