package pgbackup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// A familiar name alone is not evidence that a relation belongs to
// PocketBase. Check both databases before issuing the first DROP.
func (c *converter) clearPocketBase(main, aux *sql.Tx) error {
	ctx := c.ctx
	for _, tx := range []*sql.Tx{main, aux} {
		if _, err := tx.ExecContext(ctx, `SELECT set_config('search_path', quote_ident(current_schema()), true)`); err != nil {
			return err
		}
	}
	var catalog, other, logs bool
	if err := main.QueryRowContext(ctx, `SELECT to_regclass('_collections') IS NOT NULL,
		to_regclass('_migrations') IS NOT NULL OR to_regclass('_params') IS NOT NULL`).Scan(&catalog, &other); err != nil {
		return err
	}
	if err := aux.QueryRowContext(ctx, `SELECT to_regclass('_logs') IS NOT NULL`).Scan(&logs); err != nil {
		return err
	}
	if logs {
		table := c.systemTables(true)[0]
		// Unscoped restores can also replace a pre-tenant PocketBase table.
		if c.logTenant == "" {
			var legacy bool
			if err := aux.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT FROM pg_attribute
				WHERE attrelid = '_logs'::regclass AND attname='tenant' AND NOT attisdropped)`).Scan(&legacy); err != nil {
				return err
			}
			if legacy {
				table.columns = table.columns[:len(table.columns)-1]
			}
		}
		if err := checkRelation(ctx, aux, table, false); err != nil {
			return err
		}
		c.reuseLogs = c.logTenant != ""
	}
	if !catalog {
		if other || (logs && !c.reuseLogs) {
			return errors.New("refusing to replace existing system tables without a PocketBase catalog")
		}
	} else if err := c.clearData(main); err != nil {
		return err
	}

	if c.reuseLogs {
		_, err := aux.ExecContext(ctx, "DELETE FROM _logs WHERE tenant = $1", c.logTenant)
		return err
	}
	if logs {
		_, err := aux.ExecContext(ctx, `DROP TABLE "_logs"`)
		return err
	}
	return nil
}

func (c converter) clearData(main *sql.Tx) error {
	ctx := c.ctx
	var tables, views []string
	for _, table := range c.systemTables(false) {
		if err := checkRelation(ctx, main, table, false); err != nil {
			return err
		}
		tables = append(tables, quote(table.name))
	}
	// Migration tables can have the same columns across applications.
	var initialized bool
	if err := main.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT FROM _migrations WHERE file='1640988000_init.go'
	)`).Scan(&initialized); err != nil {
		return err
	}
	if !initialized {
		return errors.New("refusing to replace _migrations without the PocketBase initialization migration")
	}
	list, err := readCollections(ctx, main)
	if err != nil {
		return fmt.Errorf("invalid PocketBase catalog: %w", err)
	}
	for _, col := range list {
		view := col.kind == "view"
		if err := checkRelation(ctx, main, tableDefinition{col.name, col.columns()}, view); err != nil {
			return err
		}
		if view {
			views = append(views, quote(col.name))
		} else {
			tables = append(tables, quote(col.name))
		}
	}

	// A single DROP handles dependencies between views without cascading
	// into unrelated objects. Missing relations are never silently ignored.
	if len(views) > 0 {
		if _, err := main.ExecContext(ctx, "DROP VIEW "+strings.Join(views, ",")); err != nil {
			return err
		}
	}
	_, err = main.ExecContext(ctx, "DROP TABLE "+strings.Join(tables, ","))
	return err
}

func checkRelation(ctx context.Context, tx *sql.Tx, table tableDefinition, view bool) error {
	// Pin the relation and prevent changes to the catalog during verification.
	if _, err := tx.ExecContext(ctx, "LOCK TABLE "+quote(table.name)+" IN SHARE MODE"); err != nil {
		return fmt.Errorf("cannot verify PocketBase relation %q: %w", table.name, err)
	}
	kind := "r"
	if view {
		kind = "v"
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull,
			EXISTS (SELECT FROM pg_index i WHERE i.indrelid=c.oid AND i.indisprimary AND a.attnum=ANY(i.indkey))
		FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
		JOIN pg_attribute a ON a.attrelid=c.oid
		WHERE n.nspname=current_schema() AND c.relname::text=$1 AND c.relkind::text=$2
			AND NOT c.relispartition AND a.attnum>0 AND NOT a.attisdropped`, table.name, kind)
	if err != nil {
		return err
	}
	defer rows.Close()
	expected := make(map[string]string, len(table.columns))
	for _, col := range table.columns {
		expected[col.name] = col.definition
	}
	mismatch := fmt.Errorf("refusing to replace %q: unexpected PocketBase schema", table.name)
	for rows.Next() {
		var name, typ string
		var required, primary bool
		if err := rows.Scan(&name, &typ, &required, &primary); err != nil {
			return err
		}
		def, ok := expected[name]
		if !ok {
			return mismatch
		}
		delete(expected, name)
		if view {
			continue // query output types need not match field storage types
		}
		want, _, _ := strings.Cut(def, " ")
		// Accept both legacy JSON and current JSONB columns.
		if want == "VARCHAR(255)" {
			want = "character varying(255)"
		}
		jsonColumn := strings.HasPrefix(want, "JSON") && (typ == "json" || typ == "jsonb")
		if (!jsonColumn && !strings.EqualFold(typ, want)) ||
			required != strings.Contains(def, "NOT NULL") || primary != strings.Contains(def, "PRIMARY KEY") {
			return mismatch
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(expected) != 0 || len(table.columns) == 0 {
		return mismatch
	}
	return nil
}
