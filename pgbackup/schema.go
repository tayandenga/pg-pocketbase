package pgbackup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/dbutils"
	"github.com/pocketbase/pocketbase/tools/types"
)

type source interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type converter struct {
	ctx                 context.Context
	src                 source
	dst                 *sql.Tx
	toPG                bool
	aux                 bool
	maxIdentifierLength int
	logTenant           string
	reuseLogs           bool
}

type column struct {
	name, definition string
	maxSize          int64
}

func newColumn(name, definition string) column {
	return column{name: name, definition: definition}
}

func (c converter) checkIdentifier(name string) error {
	if c.toPG && len(name) > c.maxIdentifierLength {
		return fmt.Errorf("identifier %q is %d bytes, exceeds PostgreSQL max_identifier_length of %d bytes", name, len(name), c.maxIdentifierLength)
	}
	return nil
}

func (c converter) systemIndex(name, target string) error {
	if err := c.checkIdentifier(name); err != nil {
		return err
	}
	return c.exec("CREATE INDEX " + quote(name) + " ON " + target)
}

func quote(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func (c converter) exec(query string, args ...any) error {
	_, err := c.dst.ExecContext(c.ctx, query, args...)
	return err
}

var overlayMigrations = []string{
	"1640988001_params_value_text_postgres.go",
	"1640988002_jsonb_postgres.go",
	"1640988003_logs_tenant_postgres.go",
}

type tableDefinition struct {
	name    string
	columns []column
}

// Use the same definitions to create tables and to recognize existing
// PocketBase tables before a forced import.
func (c converter) systemTables(aux bool) []tableDefinition {
	now := `(strftime('%Y-%m-%d %H:%M:%fZ'))`
	applied, value := "INTEGER", "JSON"
	if c.toPG {
		now = `(to_char(NOW() AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS.MSZ'))`
		applied, value = "BIGINT", "TEXT"
	}
	id := newColumn("id", `TEXT PRIMARY KEY DEFAULT ('r'||lower(hex(randomblob(7)))) NOT NULL`)
	created := newColumn("created", "TEXT DEFAULT "+now+" NOT NULL")
	updated := newColumn("updated", created.definition)
	if aux {
		cols := []column{
			id, newColumn("level", "INTEGER DEFAULT 0 NOT NULL"), newColumn("message", "TEXT DEFAULT '' NOT NULL"),
			newColumn("data", "JSON DEFAULT '{}' NOT NULL"), created,
		}
		if c.toPG {
			cols = append(cols, newColumn("tenant", "TEXT DEFAULT '' NOT NULL"))
		}
		return []tableDefinition{{"_logs", cols}}
	}
	return []tableDefinition{
		{"_migrations", []column{
			newColumn("file", "VARCHAR(255) PRIMARY KEY NOT NULL"), newColumn("applied", applied+" NOT NULL"),
		}},
		{"_params", []column{id, newColumn("value", value+" DEFAULT NULL"), created, updated}},
		{"_collections", []column{
			id, newColumn("system", "BOOLEAN DEFAULT FALSE NOT NULL"), newColumn("type", "TEXT DEFAULT 'base' NOT NULL"),
			newColumn("name", "TEXT UNIQUE NOT NULL"), newColumn("fields", "JSON DEFAULT '[]' NOT NULL"),
			newColumn("indexes", "JSON DEFAULT '[]' NOT NULL"), newColumn("listRule", "TEXT DEFAULT NULL"),
			newColumn("viewRule", "TEXT DEFAULT NULL"), newColumn("createRule", "TEXT DEFAULT NULL"),
			newColumn("updateRule", "TEXT DEFAULT NULL"), newColumn("deleteRule", "TEXT DEFAULT NULL"),
			newColumn("options", "JSON DEFAULT '{}' NOT NULL"), created, updated,
		}},
	}
}

func (c converter) convert(aux bool) error {
	c.aux = aux
	if c.toPG {
		if err := c.dst.QueryRowContext(c.ctx, "SHOW max_identifier_length").Scan(&c.maxIdentifierLength); err != nil {
			return err
		}
	}
	for _, table := range c.systemTables(aux) {
		if err := c.table(table.name, table.columns); err != nil {
			return err
		}
	}
	if aux {
		if c.reuseLogs {
			return nil // preserve the shared table and its indexes
		}
		hour := `strftime('%Y-%m-%d %H:00:00', created)`
		message := "(message)"
		if c.toPG {
			if err := c.systemIndex("idx_logs_tenant_created", "_logs (tenant, created)"); err != nil {
				return err
			}
			hour = "left(created, 13)"
			// A full B-tree entry can exceed the page limit for long messages.
			message = `USING hash ("message")`
		}
		if err := c.systemIndex("idx_logs_level", "_logs (level)"); err != nil {
			return err
		}
		if err := c.systemIndex("idx_logs_message", "_logs "+message); err != nil {
			return err
		}
		return c.systemIndex("idx_logs_created_hour", "_logs ("+hour+")")
	}

	if c.toPG {
		for _, file := range overlayMigrations {
			if err := c.exec(`INSERT INTO _migrations (file,applied) VALUES ($1,(extract(epoch FROM now())*1000000)::bigint)`, file); err != nil {
				return err
			}
		}
	}
	if err := c.systemIndex("idx__collections_type", "_collections (type)"); err != nil {
		return err
	}
	return c.collections()
}

type collection struct {
	name, kind string
	fields     core.FieldsList
	indexes    types.JSONArray[string]
	options    []byte
}

func (col collection) columns() []column {
	columns := make([]column, 0, len(col.fields))
	for _, f := range col.fields {
		// Built-in field definitions are independent of the app instance.
		field := newColumn(f.GetName(), f.ColumnType(nil))
		if j, ok := f.(*core.JSONField); ok {
			field.maxSize = j.CalculateMaxBodySize()
		}
		columns = append(columns, field)
	}
	return columns
}

func readCollections(ctx context.Context, tx *sql.Tx) ([]collection, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name,type,system,fields,indexes,options FROM _collections ORDER BY created,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []collection
	systems := map[string]string{}
	for rows.Next() {
		var col collection
		var system bool
		if err := rows.Scan(&col.name, &col.kind, &system, &col.fields, &col.indexes, &col.options); err != nil {
			return nil, err
		}
		if col.kind != "view" && col.kind != "auth" && col.kind != "base" {
			return nil, fmt.Errorf("unknown collection type for %q", col.name)
		}
		if col.fields.GetByName("id") == nil {
			return nil, fmt.Errorf("missing id field in collection %q", col.name)
		}
		if system {
			systems[col.name] = col.kind
		}
		list = append(list, col)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for name, kind := range map[string]string{"_superusers": "auth", "_externalAuths": "base", "_mfas": "base", "_otps": "base", "_authOrigins": "base"} {
		if systems[name] != kind {
			return nil, fmt.Errorf("missing or invalid system collection %q", name)
		}
	}
	return list, nil
}

func (c converter) collections() error {
	list, err := readCollections(c.ctx, c.dst)
	if err != nil {
		return err
	}
	var views []collection
	for _, col := range list {
		if col.kind == "view" {
			if err := c.checkIdentifier(col.name); err != nil {
				return err
			}
			for _, f := range col.fields {
				if err := c.checkIdentifier(f.GetName()); err != nil {
					return err
				}
			}
			views = append(views, col)
			continue
		}
		if err := c.table(col.name, col.columns()); err != nil {
			return err
		}
		for _, index := range col.indexes {
			if err := c.exec(index); err != nil {
				return fmt.Errorf("index on %q: %w", col.name, err)
			}
		}
	}
	return c.views(views, mixedCaseColumns(list))
}

// Inspect the actual query output, since PostgreSQL folds unquoted aliases
// to lowercase. Preserve query order and PocketBase's string record IDs.
func (c converter) createView(v collection, query string, mixed map[string]string) error {
	if c.toPG && len(mixed) > 0 {
		query = quoteMixedIdentifiers(query, mixed)
	}
	from := " FROM (" + query + "\n) AS pb_view"
	rows, err := c.dst.QueryContext(c.ctx, "SELECT *"+from+" LIMIT 0")
	if err != nil {
		return err
	}
	names, err := rows.Columns()
	if err := errors.Join(err, rows.Close()); err != nil {
		return err
	}
	fields := make(map[string]string, len(v.fields))
	for _, field := range v.fields {
		fields[strings.ToLower(field.GetName())] = field.GetName()
	}
	projection := make([]string, len(names))
	for i, name := range names {
		key := strings.ToLower(name)
		alias, ok := fields[key]
		if !ok {
			return fmt.Errorf("unexpected view column %q", name)
		}
		delete(fields, key)
		expr := "pb_view." + quote(name)
		if alias == "id" {
			expr = "CAST(" + expr + " AS TEXT)"
		}
		projection[i] = expr + " AS " + quote(alias)
	}
	if len(fields) != 0 {
		return errors.New("view query is missing declared fields")
	}
	return c.exec("CREATE VIEW " + quote(v.name) + " AS SELECT " + strings.Join(projection, ",") + from)
}

// Probing the query requires referenced views to exist on both engines.
func (c converter) views(views []collection, mixed map[string]string) error {
	pending := views
	for len(pending) > 0 {
		var retry []collection
		for _, v := range pending {
			var opt struct{ ViewQuery string }
			if err := json.Unmarshal(v.options, &opt); err != nil {
				return err
			}
			if c.toPG {
				if err := c.exec("SAVEPOINT create_view"); err != nil {
					return err
				}
			}
			err := c.createView(v, opt.ViewQuery, mixed)
			if err != nil {
				var pg *pgconn.PgError
				missing := errors.As(err, &pg) && pg.Code == "42P01" || !c.toPG && strings.Contains(err.Error(), "no such table:")
				if !missing {
					return fmt.Errorf("view %q: %w", v.name, err)
				}
				if c.toPG {
					if err := c.exec("ROLLBACK TO create_view"); err != nil {
						return err
					}
				}
				retry = append(retry, v)
			}
			if c.toPG {
				if err := c.exec("RELEASE create_view"); err != nil {
					return err
				}
			}
		}
		if len(retry) == len(pending) {
			return fmt.Errorf("unresolved dependencies for view %q", retry[0].name)
		}
		pending = retry
	}
	return nil
}

// Store the same portable SQL that is used to create each index and view.
// Preserve the other options (including private auth settings) verbatim.
func (c converter) normalizeCollection(cols []column, row []any) error {
	positions := make(map[string]int, len(cols))
	for i, col := range cols {
		positions[col.name] = i
	}
	name, ok := row[positions["name"]].(string)
	if !ok || name == "" {
		return errors.New("invalid collection name")
	}
	if row[positions["type"]] == "view" {
		i := positions["options"]
		var options map[string]json.RawMessage
		if err := json.Unmarshal([]byte(fmt.Sprint(row[i])), &options); err != nil {
			return err
		}
		var query string
		if err := json.Unmarshal(options["viewQuery"], &query); err != nil {
			return err
		}
		sql, err := portableSQL(query)
		if err != nil {
			return fmt.Errorf("view %q: %w", name, err)
		}
		if sql != query {
			options["viewQuery"], _ = json.Marshal(sql)
			data, err := json.Marshal(options)
			if err != nil {
				return err
			}
			row[i] = string(data)
		}
	}
	i := positions["indexes"]
	indexes, err := c.normalizeIndexes(name, fmt.Sprint(row[i]))
	if err != nil {
		return err
	}
	row[i] = indexes
	return nil
}

func (c converter) normalizeIndexes(name string, raw string) (string, error) {
	var indexes []string
	if err := json.Unmarshal([]byte(raw), &indexes); err != nil {
		return "", err
	}
	for i, expr := range indexes {
		expr, err := portableSQL(expr)
		if err != nil {
			return "", err
		}
		idx := dbutils.ParseIndex(expr)
		idx.TableName = name
		idx.Optional = false // A name collision must abort the restore.
		if !idx.IsValid() || idx.SchemaName != "" {
			return "", fmt.Errorf("invalid index on %q", name)
		}
		if err := c.checkIdentifier(idx.IndexName); err != nil {
			return "", err
		}
		sql, err := portableSQL(idx.Build())
		if err != nil {
			return "", err
		}
		indexes[i] = sql
	}
	data, err := json.Marshal(indexes)
	return string(data), err
}

// Normalize SQLite identifier quotes (including in partial indexes) without
// touching string literals. Don't allow additional statements in metadata.
func portableSQL(s string) (string, error) {
	s = strings.TrimSpace(s)
	if strings.ContainsRune(s, '\x00') || s == "" {
		return "", errors.New("expected a single SQL expression")
	}
	var b strings.Builder
	var quoted byte
	var ended bool
	for i := 0; i < len(s); i++ {
		r := s[i]
		switch {
		case quoted != 0:
			if quoted == '`' && r == '"' {
				b.WriteByte('"')
			}
			if r == quoted {
				quoted = 0 // doubled delimiters immediately reopen the quote
				if r == '`' {
					r = '"'
				}
			}
		case strings.HasPrefix(s[i:], "--"):
			n := strings.IndexAny(s[i:], "\r\n")
			if n < 0 {
				n = len(s) - i
			}
			b.WriteString(s[i : i+n])
			i += n - 1
			continue
		case strings.HasPrefix(s[i:], "/*"):
			n := strings.Index(s[i+2:], "*/")
			if n < 0 {
				return "", errors.New("unclosed SQL comment")
			}
			b.WriteString(s[i : i+n+4])
			i += n + 3
			continue
		case ended && !strings.ContainsRune(" \t\r\n\f", rune(r)):
			return "", errors.New("expected a single SQL expression")
		case r == ';':
			ended = true
			continue
		case r == '\'' || r == '"' || r == '`':
			quoted = r
			if r == '`' {
				r = '"'
			}
		}
		b.WriteByte(r)
	}
	if quoted != 0 {
		return "", errors.New("unbalanced SQL quotes")
	}
	if b.Len() == 0 {
		return "", errors.New("expected a single SQL expression")
	}
	return b.String(), nil
}

// Collect unambiguous mixed-case column names declared across all collections
// so unquoted SQLite references (e.g. displayName) resolve on PostgreSQL.
func mixedCaseColumns(list []collection) map[string]string {
	seen := make(map[string]string)
	ambiguous := make(map[string]bool)
	for _, col := range list {
		for _, f := range col.fields {
			name := f.GetName()
			lower := strings.ToLower(name)
			if prev, ok := seen[lower]; ok && prev != name {
				ambiguous[lower] = true
			} else {
				seen[lower] = name
			}
		}
	}
	mixed := make(map[string]string)
	for lower, name := range seen {
		if !ambiguous[lower] && name != lower {
			mixed[lower] = name
		}
	}
	return mixed
}

func isIdentStart(r byte) bool {
	return r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

func isIdentChar(r byte) bool {
	return isIdentStart(r) || (r >= '0' && r <= '9') || r == '$'
}

// Quote unambiguous unquoted references to mixed-case columns without altering
// string literals, quoted identifiers, comments, aliases, table names, or calls.
func quoteMixedIdentifiers(s string, mixed map[string]string) string {
	var b strings.Builder
	b.Grow(len(s))
	var prevWord string
	var afterDot bool
	for i := 0; i < len(s); {
		r := s[i]
		switch {
		case r == '\'' || r == '"':
			quoteChar := r
			b.WriteByte(r)
			i++
			for i < len(s) {
				b.WriteByte(s[i])
				if s[i] == quoteChar {
					i++
					if i < len(s) && s[i] == quoteChar {
						b.WriteByte(s[i])
						i++
						continue
					}
					break
				}
				i++
			}
			prevWord = ""
			afterDot = false
		case strings.HasPrefix(s[i:], "--"):
			n := strings.IndexAny(s[i:], "\r\n")
			if n < 0 {
				n = len(s) - i
			}
			b.WriteString(s[i : i+n])
			i += n
		case strings.HasPrefix(s[i:], "/*"):
			n := strings.Index(s[i+2:], "*/")
			if n < 0 {
				b.WriteString(s[i:])
				return b.String()
			}
			b.WriteString(s[i : i+n+4])
			i += n + 4
		case isIdentStart(r):
			start := i
			for i < len(s) && isIdentChar(s[i]) {
				i++
			}
			tok := s[start:i]
			next := i
			for next < len(s) && (s[next] == ' ' || s[next] == '\t' || s[next] == '\r' || s[next] == '\n') {
				next++
			}
			isCall := next < len(s) && s[next] == '('
			skipPrev := !afterDot && (prevWord == "AS" || prevWord == "FROM" || prevWord == "JOIN" || prevWord == "INTO" || prevWord == "TABLE" || prevWord == "VIEW")
			if exact, ok := mixed[strings.ToLower(tok)]; ok && !isCall && !skipPrev {
				b.WriteString(quote(exact))
			} else {
				b.WriteString(tok)
			}
			prevWord = strings.ToUpper(tok)
			afterDot = false
		case r == '.':
			b.WriteByte(r)
			i++
			afterDot = true
		case r == ' ' || r == '\t' || r == '\r' || r == '\n' || r == '\f':
			b.WriteByte(r)
			i++
		default:
			b.WriteByte(r)
			i++
			prevWord = ""
			afterDot = false
		}
	}
	return b.String()
}
