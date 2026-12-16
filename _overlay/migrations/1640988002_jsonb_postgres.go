//go:build postgres

package migrations

import (
	"fmt"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// Existing installations with the default json hash class can keep their
// columns, indexes and dependent views. A restore without that class needs
// jsonb for DISTINCT, even if the source already recorded this migration.
func init() {
	core.SystemMigrations.Add(&core.Migration{
		Up: func(app core.App) error {
			if err := convertJSONColumns(app.DB(), dataJSONChanges); err != nil {
				return err
			}
			return convertJSONColumns(app.AuxDB(), auxJSONChanges)
		},
		ReapplyCondition: func(app core.App, _ *core.MigrationsRunner, _ string) (bool, error) {
			pending, err := needsJSONConversion(app.DB(), dataJSONChanges)
			if err != nil || pending {
				return pending, err
			}
			return needsJSONConversion(app.AuxDB(), auxJSONChanges)
		},
	})
}

const missingJSONHash = `NOT EXISTS (
	SELECT 1 FROM pg_opclass op JOIN pg_am am ON am.oid = op.opcmethod
	WHERE op.opcintype = 'json'::regtype AND op.opcdefault AND am.amname = 'hash'
)`

func needsJSONConversion(db dbx.Builder, query string) (bool, error) {
	var pending bool
	err := db.NewQuery(`SELECT EXISTS (` + query + `)`).Row(&pending)
	return pending, err
}

// Only touch PocketBase fields in the current schema. Group the changes so
// that even a table with many JSON fields is rewritten just once.
const dataJSONChanges = `
	SELECT format('ALTER TABLE %I.%I %s', current_schema(), t.relname,
		string_agg(format('ALTER COLUMN %I TYPE jsonb USING %I::jsonb', a.attname, a.attname),
			', ' ORDER BY a.attnum))
	FROM pg_class t JOIN pg_attribute a ON a.attrelid = t.oid
	JOIN pg_namespace n ON n.oid = t.relnamespace
	WHERE n.nspname = current_schema() AND t.relkind = 'r'
	  AND a.atttypid = 'json'::regtype AND NOT a.attisdropped
	  AND ` + missingJSONHash + `
	  AND ((t.relname = '_collections' AND a.attname IN ('fields', 'indexes', 'options'))
	    OR EXISTS (
			SELECT 1 FROM "_collections" c, json_array_elements(c.fields::json) f
			WHERE c.name = t.relname AND c.type != 'view' AND f->>'name' = a.attname
		))
	GROUP BY t.relname ORDER BY t.relname`

// json allowed NUL escapes in old log attributes. Strip only a real escape,
// preserving pairs of backslashes that represent literal backslashes.
const auxJSONChanges = `
	SELECT $ddl$ALTER TABLE "_logs" ALTER COLUMN data TYPE jsonb
		USING regexp_replace(data::text, '(?<!\\)((?:\\\\)*)\\u0000', '\1', 'g')::jsonb$ddl$
	FROM pg_attribute WHERE attrelid = '"_logs"'::regclass
	  AND attname = 'data' AND atttypid = 'json'::regtype AND NOT attisdropped
	  AND ` + missingJSONHash

func convertJSONColumns(db dbx.Builder, query string) error {
	var changes []string
	if err := db.NewQuery(query).Column(&changes); err != nil {
		return err
	}
	if len(changes) == 0 {
		return nil
	}

	return withMigrationLockTimeout(db, func() error {
		for _, change := range changes {
			if _, err := db.NewQuery(change).Execute(); err != nil {
				return fmt.Errorf("convert JSON columns (%s): %w", change, err)
			}
		}
		return nil
	})
}

func withMigrationLockTimeout(db dbx.Builder, migrate func() error) error {
	// pg_settings reports lock_timeout in milliseconds, regardless of the
	// unit used by the caller. Zero disables the timeout.
	var previous string
	var capWait bool
	if err := db.NewQuery(`SELECT current_setting('lock_timeout'), setting::bigint = 0 OR setting::bigint > 10000
		FROM pg_settings WHERE name = 'lock_timeout'`).Row(&previous, &capWait); err != nil {
		return err
	}
	if capWait {
		if _, err := db.NewQuery("SET LOCAL lock_timeout = '10s'").Execute(); err != nil {
			return err
		}
	}
	if err := migrate(); err != nil {
		return err
	}
	if capWait {
		_, err := db.NewQuery("SELECT set_config('lock_timeout', {:timeout}, true)").
			Bind(dbx.Params{"timeout": previous}).Execute()
		return err
	}
	return nil
}
