//go:build !postgres

package core

import (
	"fmt"
	"log/slog"

	"github.com/pocketbase/dbx"
)

const jsonColumnType = "JSON"

type viewInfo struct {
	Name string `db:"name"`
	SQL  string `db:"sql"`
}

// listAllViews returns all views from sqlite_master.
func listAllViews(txApp App) ([]viewInfo, error) {
	var views []viewInfo
	err := txApp.DB().Select("name", "sql").
		From("sqlite_master").
		AndWhere(dbx.NewExp("sql is not null")).
		AndWhere(dbx.HashExp{"type": "view"}).
		All(&views)
	return views, err
}

// postSyncOptimize runs PRAGMA optimize per SQLite recommendations.
func postSyncOptimize(app *BaseApp) {
	_, optimizeErr := app.NonconcurrentDB().NewQuery("PRAGMA optimize").Execute()
	if optimizeErr != nil {
		app.Logger().Warn("Failed to run PRAGMA optimize after record table sync", slog.String("error", optimizeErr.Error()))
	}
}

// singleToMultipleSQL copies a single value column into its new multiple
// (json array) column.
func singleToMultipleSQL(table, column, oldColumn string) string {
	return fmt.Sprintf(
		`UPDATE {{%s}} set [[%s]] = (
							CASE
								WHEN COALESCE([[%s]], '') = ''
								THEN '[]'
								ELSE (
									CASE
										WHEN json_valid([[%s]]) AND json_type([[%s]]) == 'array'
										THEN [[%s]]
										ELSE json_array([[%s]])
									END
								)
							END
						)`,
		table,
		column,
		oldColumn,
		oldColumn,
		oldColumn,
		oldColumn,
		oldColumn,
	)
}

// multipleToSingleSQL copies a multiple (json array) column into its new
// single value column, keeping only the last element.
func multipleToSingleSQL(table, column, oldColumn string) string {
	return fmt.Sprintf(
		`UPDATE {{%s}} set [[%s]] = (
						CASE
							WHEN COALESCE([[%s]], '[]') = '[]'
							THEN ''
							ELSE (
								CASE
									WHEN json_valid([[%s]]) AND json_type([[%s]]) == 'array'
									THEN COALESCE(json_extract([[%s]], '$[#-1]'), '')
									ELSE [[%s]]
								END
							)
						END
					)`,
		table,
		column,
		oldColumn,
		oldColumn,
		oldColumn,
		oldColumn,
		oldColumn,
	)
}
