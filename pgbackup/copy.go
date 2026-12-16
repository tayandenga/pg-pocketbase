package pgbackup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Copy stored rows, bypassing record setters and lifecycle hooks (which
// would rotate credentials and regenerate timestamps). Project only fields
// declared by PocketBase, in the same order on both sides.
func (c converter) table(name string, cols []column) error {
	if err := c.copyTable(name, cols); err != nil {
		return fmt.Errorf("table %q: %w", name, err)
	}
	return nil
}

func (c converter) copyTable(name string, cols []column) error {
	if len(cols) == 0 {
		return errors.New("no fields")
	}
	var names, defs, params []string
	for i, col := range cols {
		q := quote(col.name)
		names = append(names, q)
		def := strings.Replace(col.definition, "JSONB ", "JSON ", 1)
		if c.toPG {
			def = strings.Replace(def, "JSON ", "JSONB ", 1)
		}
		defs = append(defs, q+" "+def)
		params = append(params, "$"+strconv.Itoa(i+1))
	}
	table := quote(name)
	if err := c.exec("CREATE TABLE " + table + " (" + strings.Join(defs, ",") + ")"); err != nil {
		return err
	}
	if c.src == nil {
		return nil // auxiliary schema without logs
	}

	// Qualify every source column so SQLite can't treat a missing column
	// as a double-quoted string literal.
	rows, err := c.src.QueryContext(c.ctx, "SELECT s."+strings.Join(names, ",s.")+" FROM "+table+" AS s")
	if err != nil {
		return err
	}
	defer rows.Close()
	stmt, err := c.dst.PrepareContext(c.ctx, "INSERT INTO "+table+" ("+strings.Join(names, ",")+") VALUES ("+strings.Join(params, ",")+")")
	if err != nil {
		return err
	}
	defer stmt.Close()
	values := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range values {
		ptrs[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		if name == "_migrations" && slices.Contains(overlayMigrations, fmt.Sprint(values[0])) {
			continue
		}
		for i, col := range cols {
			if values[i] == nil {
				continue
			}
			v, err := c.value(name, col, values[i])
			if err != nil {
				return fmt.Errorf("field %q: %w", col.name, err)
			}
			values[i] = v
		}
		if name == "_collections" {
			if err := normalizeCollection(cols, values); err != nil {
				return err
			}
		}
		if _, err := stmt.ExecContext(c.ctx, values...); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (c converter) value(table string, col column, v any) (any, error) {
	if raw, ok := v.([]byte); ok {
		v = string(raw)
	}
	switch {
	case strings.HasPrefix(col.definition, "BOOLEAN"):
		switch v {
		case false, int64(0):
			if c.toPG {
				return false, nil
			}
			return 0, nil
		case true, int64(1):
			if c.toPG {
				return true, nil
			}
			return 1, nil
		}
		return nil, errors.New("invalid boolean")
	case strings.HasPrefix(col.definition, "JSON") && table != "_params":
		raw := fmt.Sprint(v)
		if c.toPG {
			raw = stripNUL(raw)
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, []byte(raw)); err != nil {
			return nil, err
		}
		return compact.String(), nil
	case c.toPG:
		if text, ok := v.(string); ok {
			return strings.ReplaceAll(text, "\x00", ""), nil
		}
	}
	return v, nil
}

// Remove real NULs and JSON NUL escapes without disturbing literal
// backslashes or decoding numbers through float64. PostgreSQL jsonb
// resolves duplicate keys after normalization, keeping the last value.
func stripNUL(s string) string {
	s = strings.ReplaceAll(s, "\x00", "")
	if !strings.Contains(s, `\u0000`) {
		return s
	}
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			if strings.HasPrefix(s[i:], `\u0000`) {
				i += 5
				continue
			}
			out.WriteByte(s[i])
			i++
		}
		out.WriteByte(s[i])
	}
	return out.String()
}
