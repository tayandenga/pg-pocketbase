//go:build !postgres

package core

// paramCastExpr returns the parameter placeholder as-is for SQLite.
func paramCastExpr(placeholder string) string {
	return "{:" + placeholder + "}"
}
