//go:build !postgres

package core

import "fmt"

// bodyEachTable is the table expression that expands the JSON array bound
// to placeholder into one row per item, with the item in column "value".
func bodyEachTable(placeholder string) string {
	return fmt.Sprintf("json_each({:%s})", placeholder)
}

// bodyEachParam is the bound value for bodyEachTable.
func bodyEachParam(raw []byte) any {
	return raw
}
