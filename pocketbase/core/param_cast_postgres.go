//go:build postgres

package core

// paramCastExpr wraps a parameter placeholder to ensure PostgreSQL
// receives it as text type. PocketBase's auth field values can arrive
// as JSON-typed parameters via pgx, causing "could not identify an
// equality operator for type json" when compared with IS DISTINCT FROM.
func paramCastExpr(placeholder string) string {
	return "({:" + placeholder + "})::text"
}
