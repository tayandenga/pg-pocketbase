//go:build postgres

package core

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"log"
	"strings"
	"unicode/utf8"

	"github.com/pocketbase/pocketbase/tools/types"
)

func sanitizeLogMessage(message string) string {
	message = strings.ToValidUTF8(strings.ReplaceAll(message, "\x00", ""), "\uFFFD")
	if len(message) <= defaultMaxLogMessageSize {
		return message
	}
	end := defaultMaxLogMessageSize
	for !utf8.RuneStart(message[end]) {
		end--
	}
	return message[:end]
}

// Keep complete attributes. Look one byte beyond the limit so a number
// cut between digits cannot be mistaken for a shorter, valid value.
func truncateLogData(raw []byte, limit int64) types.JSONMap[any] {
	decoder := json.NewDecoder(bytes.NewReader(raw[:limit+1]))
	decoder.UseNumber()
	data := types.JSONMap[any]{}
	if _, err := decoder.Token(); err != nil {
		return data
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			break
		}
		var value any
		if err := decoder.Decode(&value); err != nil || decoder.InputOffset() > limit {
			break
		}
		data[key.(string)] = value
	}
	return data
}

// Work on the freshly encoded JSON so keys, nested strings and raw JSON
// are covered without mutating caller data or rounding large numbers.
// Skip each escape as a unit so a literal "\\u0000" stays intact.
func sanitizeLogJSON(raw []byte) ([]byte, error) {
	const nul = `\u0000`
	if !bytes.Contains(raw, []byte(nul)) {
		return raw, nil
	}
	size := len(raw)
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
	// jsontext checks for duplicate names at every depth.
	if len(out) == size || jsontext.Value(out).IsValid() {
		return out, nil
	}

	// Stripping NULs can collapse distinct keys at any depth. Match jsonb's
	// last-key-wins behavior on legacy json too, without rounding numbers.
	decoder := json.NewDecoder(bytes.NewReader(out))
	decoder.UseNumber()
	var data types.JSONMap[any]
	if err := decoder.Decode(&data); err != nil {
		return nil, err
	}
	return data.MarshalJSON()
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
