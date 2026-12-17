//go:build postgres

package migrations

import "github.com/pocketbase/pocketbase/core"

// A full B-tree entry can exceed the page limit for long messages. Only
// replace the original stock single-column index, preserving custom indexes.
const legacyLogMessageIndex = `EXISTS (
	SELECT FROM pg_index i
	JOIN pg_class idx ON idx.oid = i.indexrelid
	JOIN pg_am am ON am.oid = idx.relam
	JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = i.indkey[0]
	JOIN pg_opclass oc ON oc.oid = i.indclass[0]
	WHERE i.indrelid = '_logs'::regclass AND i.indexrelid = to_regclass('idx_logs_message')
	  AND am.amname = 'btree' AND a.attname = 'message'
	  AND i.indnatts = 1 AND i.indnkeyatts = 1
	  AND NOT i.indisunique AND NOT i.indisexclusion
	  AND i.indexprs IS NULL AND i.indpred IS NULL
	  AND oc.opcdefault AND i.indcollation[0] = a.attcollation
	  AND i.indoption[0] = 0 AND idx.reloptions IS NULL
)`

// The migration history belongs to the data database. A different app can
// already have upgraded the shared auxiliary table, or it can be replaced
// independently by a restore.
func init() {
	core.SystemMigrations.Add(&core.Migration{
		Up: func(app core.App) error {
			db := app.AuxDB()
			return withMigrationLockTimeout(db, func() error {
				if _, err := db.NewQuery(`
					ALTER TABLE {{_logs}} ADD COLUMN IF NOT EXISTS [[tenant]] TEXT DEFAULT '' NOT NULL;
					CREATE INDEX IF NOT EXISTS idx_logs_tenant_created ON {{_logs}} ([[tenant]], [[created]]);
				`).Execute(); err != nil {
					return err
				}

				var legacy bool
				if err := db.NewQuery("SELECT " + legacyLogMessageIndex).Row(&legacy); err != nil || !legacy {
					return err
				}
				_, err := db.NewQuery(`
					DROP INDEX idx_logs_message;
					CREATE INDEX idx_logs_message ON {{_logs}} USING hash ([[message]]);
				`).Execute()
				return err
			})
		},
		ReapplyCondition: func(app core.App, _ *core.MigrationsRunner, _ string) (bool, error) {
			var pending bool
			err := app.AuxDB().NewQuery("SELECT to_regclass('idx_logs_tenant_created') IS NULL OR " + legacyLogMessageIndex).Row(&pending)
			return pending, err
		},
	})
}
