//go:build postgres

package migrations

import "github.com/pocketbase/pocketbase/core"

// The migration history belongs to the data database. A different app can
// already have upgraded the shared auxiliary table, or it can be replaced
// independently by a restore.
func init() {
	core.SystemMigrations.Add(&core.Migration{
		Up: func(app core.App) error {
			_, err := app.AuxDB().NewQuery(`
				ALTER TABLE {{_logs}} ADD COLUMN IF NOT EXISTS [[tenant]] TEXT DEFAULT '' NOT NULL;
				CREATE INDEX IF NOT EXISTS idx_logs_tenant_created ON {{_logs}} ([[tenant]], [[created]]);
			`).Execute()
			return err
		},
		ReapplyCondition: func(app core.App, _ *core.MigrationsRunner, _ string) (bool, error) {
			var missing bool
			err := app.AuxDB().NewQuery("SELECT to_regclass('idx_logs_tenant_created') IS NULL").Row(&missing)
			return missing, err
		},
	})
}
