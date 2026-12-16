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
	ctx  context.Context
	src  source
	dst  *sql.Tx
	toPG bool
}

type column struct {
	name, definition string
}

func quote(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func (c converter) exec(query string, args ...any) error {
	_, err := c.dst.ExecContext(c.ctx, query, args...)
	return err
}

var overlayMigrations = []string{
	"1640988001_params_value_text_postgres.go",
	"1640988002_jsonb_postgres.go",
}

// Only the three metadata tables and the log table lack a collection
// definition. Keep their defaults in sync with PocketBase's init migrations.
func (c converter) convert(aux bool) error {
	now := `(strftime('%Y-%m-%d %H:%M:%fZ'))`
	hour := `strftime('%Y-%m-%d %H:00:00', created)`
	applied, value := "INTEGER", "JSON"
	if c.toPG {
		now = `(to_char(NOW() AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS.MSZ'))`
		hour = "left(created, 13)"
		applied, value = "BIGINT", "TEXT"
	}
	id := column{"id", `TEXT PRIMARY KEY DEFAULT ('r'||lower(hex(randomblob(7)))) NOT NULL`}
	created := column{"created", "TEXT DEFAULT " + now + " NOT NULL"}
	updated := column{"updated", created.definition}
	if aux {
		if err := c.table("_logs", []column{
			id, {"level", "INTEGER DEFAULT 0 NOT NULL"}, {"message", "TEXT DEFAULT '' NOT NULL"},
			{"data", "JSON DEFAULT '{}' NOT NULL"}, created,
		}); err != nil {
			return err
		}
		for _, idx := range []string{"level ON _logs (level)", "message ON _logs (message)", "created_hour ON _logs (" + hour + ")"} {
			if err := c.exec("CREATE INDEX idx_logs_" + idx); err != nil {
				return err
			}
		}
		return nil
	}

	if err := c.table("_migrations", []column{
		{"file", "VARCHAR(255) PRIMARY KEY NOT NULL"}, {"applied", applied + " NOT NULL"},
	}); err != nil {
		return err
	}
	if c.toPG {
		for _, file := range overlayMigrations {
			if err := c.exec(`INSERT INTO _migrations (file,applied) VALUES ($1,(extract(epoch FROM now())*1000000)::bigint)`, file); err != nil {
				return err
			}
		}
	}
	if err := c.table("_params", []column{id, {"value", value + " DEFAULT NULL"}, created, updated}); err != nil {
		return err
	}
	if err := c.table("_collections", []column{
		id, {"system", "BOOLEAN DEFAULT FALSE NOT NULL"}, {"type", "TEXT DEFAULT 'base' NOT NULL"},
		{"name", "TEXT UNIQUE NOT NULL"}, {"fields", "JSON DEFAULT '[]' NOT NULL"},
		{"indexes", "JSON DEFAULT '[]' NOT NULL"}, {"listRule", "TEXT DEFAULT NULL"},
		{"viewRule", "TEXT DEFAULT NULL"}, {"createRule", "TEXT DEFAULT NULL"},
		{"updateRule", "TEXT DEFAULT NULL"}, {"deleteRule", "TEXT DEFAULT NULL"},
		{"options", "JSON DEFAULT '{}' NOT NULL"}, created, updated,
	}); err != nil {
		return err
	}
	if err := c.exec("CREATE INDEX idx__collections_type ON _collections (type)"); err != nil {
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

func (c converter) collections() error {
	rows, err := c.dst.QueryContext(c.ctx, `SELECT name,type,fields,indexes,options FROM _collections ORDER BY created,id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var list []collection
	for rows.Next() {
		var col collection
		if err := rows.Scan(&col.name, &col.kind, &col.fields, &col.indexes, &col.options); err != nil {
			return err
		}
		list = append(list, col)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var views []collection
	seen := map[string]bool{}
	for _, col := range list {
		switch col.kind {
		case "view":
			views = append(views, col)
			continue
		case "base", "auth":
		default:
			return fmt.Errorf("unknown collection type for %q", col.name)
		}
		seen[col.name] = true
		var columns []column
		for _, f := range col.fields {
			// Built-in field definitions are independent of the app instance.
			columns = append(columns, column{f.GetName(), f.ColumnType(nil)})
		}
		if err := c.table(col.name, columns); err != nil {
			return err
		}
		for _, index := range col.indexes {
			if err := c.exec(index); err != nil {
				return fmt.Errorf("index on %q: %w", col.name, err)
			}
		}
	}
	for _, name := range []string{"_superusers", "_externalAuths", "_mfas", "_otps", "_authOrigins"} {
		if !seen[name] {
			return fmt.Errorf("missing system collection %q", name)
		}
	}
	return c.views(views)
}

// SQLite defers resolving view dependencies. PostgreSQL requires each
// referenced view to exist already, so retry missing dependencies in passes.
func (c converter) views(views []collection) error {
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
			err := c.exec("CREATE VIEW " + quote(v.name) + " AS SELECT * FROM (" + opt.ViewQuery + "\n) AS pb_view")
			if err != nil {
				var pg *pgconn.PgError
				if !c.toPG || !errors.As(err, &pg) || pg.Code != "42P01" {
					return fmt.Errorf("view %q: %w", v.name, err)
				}
				if err := c.exec("ROLLBACK TO create_view"); err != nil {
					return err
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
	if !c.toPG {
		for _, v := range views {
			if err := c.exec("SELECT * FROM " + quote(v.name) + " LIMIT 0"); err != nil {
				return fmt.Errorf("view %q: %w", v.name, err)
			}
		}
	}
	return nil
}

// Store the same portable SQL that is used to create each index and view.
// Preserve the other options (including private auth settings) verbatim.
func normalizeCollection(cols []column, row []any) error {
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
	indexes, err := normalizeIndexes(name, fmt.Sprint(row[i]))
	if err != nil {
		return err
	}
	row[i] = indexes
	return nil
}

func normalizeIndexes(name string, raw string) (string, error) {
	var indexes []string
	if err := json.Unmarshal([]byte(raw), &indexes); err != nil {
		return "", err
	}
	for i, expr := range indexes {
		idx := dbutils.ParseIndex(expr)
		idx.TableName = name
		if !idx.IsValid() || idx.SchemaName != "" {
			return "", fmt.Errorf("invalid index on %q", name)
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
	s = strings.TrimSuffix(strings.TrimSpace(s), ";")
	if strings.ContainsAny(s, ";\x00") || s == "" {
		return "", errors.New("expected a single SQL expression")
	}
	var b strings.Builder
	var quoted rune
	for _, r := range s {
		switch {
		case quoted == 0 && (r == '\'' || r == '"' || r == '`'):
			quoted = r
			if r == '`' {
				r = '"'
			}
		case quoted == r:
			quoted = 0
			if r == '`' {
				r = '"'
			}
		case quoted == '`' && r == '"':
			b.WriteRune('"')
		}
		b.WriteRune(r)
	}
	if quoted != 0 {
		return "", errors.New("unbalanced SQL quotes")
	}
	return b.String(), nil
}
