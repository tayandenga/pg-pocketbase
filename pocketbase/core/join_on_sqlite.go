//go:build !postgres

package core

import "github.com/pocketbase/dbx"

// joinOnClause returns the ON expression of a resolver join.
//
// SQLite accepts a LEFT JOIN without ON (a cross join), so the expression is
// used as is.
func joinOnClause(on dbx.Expression) dbx.Expression {
	return on
}
