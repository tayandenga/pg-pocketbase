//go:build postgres

package migrations

func initParamsSQL() string {
	return `
		CREATE TABLE {{_params}} (
			[[id]]      TEXT PRIMARY KEY DEFAULT ('r'||lower(hex(randomblob(7)))) NOT NULL,
			[[value]]   TEXT DEFAULT NULL,
			[[created]] TEXT DEFAULT (to_char(NOW() AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS.MSZ')) NOT NULL,
			[[updated]] TEXT DEFAULT (to_char(NOW() AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS.MSZ')) NOT NULL
		);
	`
}

func initCollectionsSQL() string {
	return `
		CREATE TABLE {{_collections}} (
			[[id]]         TEXT PRIMARY KEY DEFAULT ('r'||lower(hex(randomblob(7)))) NOT NULL,
			[[system]]     BOOLEAN DEFAULT FALSE NOT NULL,
			[[type]]       TEXT DEFAULT 'base' NOT NULL,
			[[name]]       TEXT UNIQUE NOT NULL,
			[[fields]]     JSONB DEFAULT '[]' NOT NULL,
			[[indexes]]    JSONB DEFAULT '[]' NOT NULL,
			[[listRule]]   TEXT DEFAULT NULL,
			[[viewRule]]   TEXT DEFAULT NULL,
			[[createRule]] TEXT DEFAULT NULL,
			[[updateRule]] TEXT DEFAULT NULL,
			[[deleteRule]] TEXT DEFAULT NULL,
			[[options]]    JSONB DEFAULT '{}' NOT NULL,
			[[created]]    TEXT DEFAULT (to_char(NOW() AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS.MSZ')) NOT NULL,
			[[updated]]    TEXT DEFAULT (to_char(NOW() AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS.MSZ')) NOT NULL
		);

		CREATE INDEX IF NOT EXISTS idx__collections_type on {{_collections}} ([[type]]);
	`
}
