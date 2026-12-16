//go:build postgres

package core

import "fmt"

const jsonColumnType = "JSONB"

type viewInfo struct {
	Name string `db:"name"`
	SQL  string `db:"sql"`
}

// listAllViews returns all views from pg_views.
func listAllViews(txApp App) ([]viewInfo, error) {
	var views []viewInfo
	err := txApp.DB().NewQuery(`
		SELECT viewname AS name, definition AS sql
		FROM pg_views
		WHERE schemaname = current_schema()
	`).All(&views)
	return views, err
}

// postSyncOptimize is a no-op on PostgreSQL (PRAGMA is SQLite-specific).
func postSyncOptimize(app *BaseApp) {
	// PostgreSQL uses autovacuum; no manual optimization needed here.
}

// singleToMultipleSQL copies a single value column (TEXT) into its new
// multiple column (JSON array).
//
// Same result as the SQLite statement: empty -> [], a json array is kept,
// anything else becomes a one element array. Validity and the cast are
// separate CASE branches (see dbutils.JSONEach).
func singleToMultipleSQL(table, column, oldColumn string) string {
	return fmt.Sprintf(
		`UPDATE {{%s}} SET [[%s]] = (
			CASE
				WHEN COALESCE([[%s]]::text, '') = '' THEN '[]'::jsonb
				WHEN NOT json_valid([[%s]]::text) THEN jsonb_build_array([[%s]])
				WHEN jsonb_typeof([[%s]]::text::jsonb) = 'array' THEN [[%s]]::text::jsonb
				ELSE jsonb_build_array([[%s]])
			END
		)`,
		table,
		column,
		oldColumn,
		oldColumn,
		oldColumn,
		oldColumn,
		oldColumn,
		oldColumn,
	)
}

// multipleToSingleSQL copies a multiple column (JSON array) into its new
// single value column (TEXT), keeping only the last element.
//
// Same result as the SQLite statement: an empty array -> empty text, an array ->
// its last element as text (strings unquoted), anything else as is.
func multipleToSingleSQL(table, column, oldColumn string) string {
	return fmt.Sprintf(
		`UPDATE {{%s}} SET [[%s]] = (
			CASE
				WHEN COALESCE([[%s]]::text, '[]') = '[]' THEN ''
				WHEN NOT json_valid([[%s]]::text) THEN [[%s]]::text
				WHEN jsonb_typeof([[%s]]::text::jsonb) = 'array'
					THEN COALESCE(([[%s]]::text::jsonb) ->> -1, '')
				ELSE [[%s]]::text
			END
		)`,
		table,
		column,
		oldColumn,
		oldColumn,
		oldColumn,
		oldColumn,
		oldColumn,
		oldColumn,
	)
}
