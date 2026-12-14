//go:build !postgres

package core

import "github.com/pocketbase/dbx"

// deduplicateJoinedQuery removes the duplicate rows that the joins of the
// resolver may produce.
func deduplicateJoinedQuery(r *RecordFieldResolver, query *dbx.SelectQuery) {
	query.Distinct(true)
}
