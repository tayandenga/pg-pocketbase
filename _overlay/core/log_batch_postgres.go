//go:build postgres

package core

import (
	"bytes"
	"log"
	"strings"
)

func sanitizeLogMessage(message string) string {
	return strings.ReplaceAll(message, "\x00", "")
}

// Work on the freshly encoded JSON so keys, nested strings and raw JSON
// are covered without mutating caller data or rounding large numbers.
// Skip each escape as a unit so a literal "\\u0000" stays intact.
func sanitizeLogJSON(raw []byte) []byte {
	const nul = `\u0000`
	if !bytes.Contains(raw, []byte(nul)) {
		return raw
	}
	out := raw[:0]
	for len(raw) > 0 {
		if bytes.HasPrefix(raw, []byte(nul)) {
			raw = raw[len(nul):]
			continue
		}
		n := 1
		if raw[0] == '\\' {
			n = 2 // valid JSON always has a byte following a backslash
		}
		out = append(out, raw[:n]...)
		raw = raw[n:]
	}
	return out
}

// A rejected INSERT aborts the transaction until we roll back to the
// savepoint. Only a failure to manage the savepoint aborts the batch.
func saveBatchLog(txApp App, model *Log) error {
	db := txApp.AuxDB()
	if _, err := db.NewQuery("SAVEPOINT pb_log_row").Execute(); err != nil {
		return err
	}
	if err := txApp.AuxSave(model); err != nil {
		// A database error (including a trigger exception) can echo the row.
		log.Printf("Failed to write log id=%s level=%d (%T)", model.Id, model.Level, err)
		if _, err := db.NewQuery("ROLLBACK TO SAVEPOINT pb_log_row").Execute(); err != nil {
			return err
		}
	}
	_, err := db.NewQuery("RELEASE SAVEPOINT pb_log_row").Execute()
	return err
}
