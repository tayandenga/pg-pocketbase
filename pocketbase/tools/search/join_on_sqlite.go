//go:build !postgres

package search

// missingJoinOn is appended to a multi-match LEFT JOIN that has no condition.
// SQLite accepts a LEFT JOIN without ON, so nothing is added.
func missingJoinOn() string {
	return ""
}
