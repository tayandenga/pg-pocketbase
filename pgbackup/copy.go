package pgbackup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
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
	if err := c.checkIdentifier(name); err != nil {
		return err
	}
	if len(cols) == 0 {
		return errors.New("no fields")
	}
	// A main database collection can also be named _logs.
	systemLogs := c.aux && name == "_logs"
	var names, defs, params, projection []string
	var args []any
	for i, col := range cols {
		if err := c.checkIdentifier(col.name); err != nil {
			return err
		}
		q := quote(col.name)
		names = append(names, q)
		if c.toPG && systemLogs && col.name == "tenant" {
			// A portable archive never supplies a tenant, even if a custom
			// source table happens to include such a column.
			projection = append(projection, "$1")
			args = append(args, c.logTenant)
		} else {
			projection = append(projection, "s."+q)
		}
		def := strings.Replace(col.definition, "JSONB ", "JSON ", 1)
		if c.toPG {
			def = strings.Replace(def, "JSON ", "JSONB ", 1)
		}
		defs = append(defs, q+" "+def)
		params = append(params, "$"+strconv.Itoa(i+1))
	}
	table := quote(name)
	if !systemLogs || !c.reuseLogs {
		if err := c.exec("CREATE TABLE " + table + " (" + strings.Join(defs, ",") + ")"); err != nil {
			return err
		}
	}
	if c.src == nil {
		return nil // auxiliary schema without logs
	}

	// Qualify every source column so SQLite can't treat a missing column
	// as a double-quoted string literal.
	query := "SELECT " + strings.Join(projection, ",") + " FROM " + table + " AS s"
	if !c.toPG && systemLogs && c.logTenant != "" {
		query += " WHERE s.tenant = $1"
		args = append(args, c.logTenant)
	}
	rows, err := c.src.QueryContext(c.ctx, query, args...)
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
			if err := c.normalizeCollection(cols, values); err != nil {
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
		raw = compact.String()
		if !c.toPG {
			if col.maxSize > 0 && int64(len(raw)) > col.maxSize {
				var err error
				raw, err = shortenJSONNumbers(raw)
				if err != nil {
					return nil, err
				}
				if int64(len(raw)) > col.maxSize {
					return nil, fmt.Errorf("JSON value exceeds MaxSize of %d bytes", col.maxSize)
				}
			}
			// SQLite gives JSON columns numeric affinity. Bind exact int64/float64
			// values natively so json_extract and filters work; fall back to BLOB
			// only for larger unrepresentable numbers (>4 bytes, never JSONB).
			if raw[0] == '-' || raw[0] >= '0' && raw[0] <= '9' {
				return sqliteJSONNumber(raw, col.maxSize), nil
			}
		}
		return raw, nil
	case !c.toPG && strings.HasPrefix(col.definition, "NUMERIC"):
		return sqliteNumber(fmt.Sprint(v))
	case c.toPG:
		if text, ok := v.(string); ok {
			return strings.ReplaceAll(text, "\x00", ""), nil
		}
	}
	return v, nil
}

// Bind exact SQLite integers and floats natively so json_extract and PocketBase
// filters see real numbers. Values that lose precision in int64/float64 always
// exceed 4 bytes, so a BLOB fallback never collides with SQLite's binary JSONB
// header bytes ('3'..'9' encode 3-byte payloads, total length 4).
func sqliteJSONNumber(raw string, maxSize int64) any {
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil && strconv.FormatInt(n, 10) == raw {
		return n
	}
	if f, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		rOrig, ok1 := new(big.Rat).SetString(raw)
		rFmt, ok2 := new(big.Rat).SetString(strconv.FormatFloat(f, 'f', -1, 64))
		if ok1 && ok2 && rOrig.Cmp(rFmt) == 0 && (len(raw) <= 4 || maxSize == 0 || int64(len(strconv.FormatFloat(f, 'g', -1, 64))) <= maxSize) {
			return f
		}
	}
	return []byte(raw)
}

// PostgreSQL NUMERIC arrives as a decimal string. Bind an integer or REAL
// directly and check the decimal representation pgx will send on reimport.
func sqliteNumber(raw string) (any, error) {
	raw = trimFraction(raw)
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return n, nil
	}
	n, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || strconv.FormatFloat(n, 'f', -1, 64) != raw {
		return nil, errors.New("NUMERIC value cannot roundtrip through SQLite without loss")
	}
	return n, nil
}

func trimFraction(s string) string {
	if strings.Contains(s, ".") {
		return strings.TrimSuffix(strings.TrimRight(s, "0"), ".")
	}
	return s
}

// jsonb expands exponents. Rewrite only number tokens, preserving strings,
// object order and every significant digit, even beyond float64 precision.
func shortenJSONNumbers(raw string) (string, error) {
	d := json.NewDecoder(strings.NewReader(raw))
	d.UseNumber()
	var out strings.Builder
	last := 0
	for {
		token, err := d.Token()
		if err == io.EOF {
			out.WriteString(raw[last:])
			return out.String(), nil
		}
		if err != nil {
			return "", err
		}
		n, ok := token.(json.Number)
		if !ok || strings.ContainsAny(n.String(), "eE") {
			continue
		}
		end := int(d.InputOffset())
		out.WriteString(raw[last : end-len(n)])
		last = end
		plain := trimFraction(n.String())
		sign := ""
		if strings.HasPrefix(plain, "-") {
			sign, plain = "-", plain[1:]
		}
		whole, fraction, _ := strings.Cut(plain, ".")
		digits := strings.TrimLeft(whole+fraction, "0")
		if digits == "" {
			out.WriteByte('0')
			continue
		}
		mantissa := strings.TrimRight(digits, "0")
		exponent := len(digits) - len(mantissa) - len(fraction)
		short := mantissa + "e" + strconv.Itoa(exponent)
		out.WriteString(sign)
		if len(short) < len(plain) {
			out.WriteString(short)
		} else {
			out.WriteString(plain)
		}
	}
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
