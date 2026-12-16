//go:build postgres

package core

import "github.com/pocketbase/dbx"

// logsStatsDateExpr truncates timestamps to the hour for grouping.
// Uses left() to extract "YYYY-MM-DD HH" prefix and appends ":00:00".
const logsStatsDateExpr = "left(created, 13) || ':00:00'"

func logTenant(app App) string {
	name, _ := app.Store().Get("pgpb_log_tenant").(string)
	return name
}

func setLogTenant(app App, row map[string]any) {
	row["tenant"] = logTenant(app)
}

// LogTenantFilter restricts log queries and bulk deletes to this application.
// Empty tenants retain the original database-wide behavior.
func LogTenantFilter(app App) dbx.Expression {
	if tenant := logTenant(app); tenant != "" {
		return dbx.HashExp{"tenant": tenant}
	}
	return nil
}

func modelPKFilter(app App, m Model, id any) dbx.HashExp {
	where := dbx.HashExp{idColumn: id}
	if _, ok := m.(*Log); ok {
		if tenant := logTenant(app); tenant != "" {
			where["tenant"] = tenant
		}
	}
	return where
}
