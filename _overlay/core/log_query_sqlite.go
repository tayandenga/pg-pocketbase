//go:build !postgres

package core

import "github.com/pocketbase/dbx"

// logsStatsDateExpr truncates timestamps to the hour for grouping.
const logsStatsDateExpr = "strftime('%Y-%m-%d %H:00:00', created)"

func setLogTenant(App, map[string]any) {}

// LogTenantFilter leaves SQLite log queries unscoped.
func LogTenantFilter(App) dbx.Expression { return nil }

func modelPKFilter(_ App, _ Model, id any) dbx.HashExp {
	return dbx.HashExp{idColumn: id}
}
