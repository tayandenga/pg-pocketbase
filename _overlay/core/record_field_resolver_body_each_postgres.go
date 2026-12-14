//go:build postgres

package core

import "fmt"

// bodyEachTable is the table expression that expands the JSON array bound
// to placeholder into one row per item, with the item in column "value".
// jsonb_array_elements_text names its column "value" and yields scalars as
// text and JSON null as NULL, like SQLite's json_each.
func bodyEachTable(placeholder string) string {
	return fmt.Sprintf("jsonb_array_elements_text({:%s}::jsonb)", placeholder)
}

// bodyEachParam is the bound value for bodyEachTable: text, because a []byte
// is bound as bytea, which does not cast to jsonb.
func bodyEachParam(raw []byte) any {
	return string(raw)
}
