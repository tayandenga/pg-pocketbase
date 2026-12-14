//go:build postgres

package search

// missingJoinOn is appended to a multi-match LEFT JOIN that has no condition.
// PostgreSQL requires ON for a LEFT JOIN, so the cross join is spelled out.
func missingJoinOn() string {
	return " ON TRUE"
}
