//go:build postgres

package search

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
