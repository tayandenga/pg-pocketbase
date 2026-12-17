package pgpb

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"
)

func TestLogTenantIsolation(t *testing.T) {
	suffix := randomSuffix()
	one, two, aux := "pgpb_one_"+suffix, "pgpb_two_"+suffix, "pgpb_logs_"+suffix
	u := restrictedDatabases(t, one, two, aux)
	t.Setenv("PGPB_LOG_TENANT", "beta")
	start := func(data string, options ...Option) *pocketbase.PocketBase {
		t.Helper()
		opts := []Option{WithDataDBName(data), WithAuxDBName(aux), WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir()})}
		app := NewWithPostgres(u.String(), append(opts, options...)...)
		t.Cleanup(func() { shutdownTestApp(app) })
		if err := app.Bootstrap(); err != nil {
			t.Fatal(err)
		}
		return app
	}
	a, b := start(one, WithLogTenant("alpha")), start(two)
	all := start(two, WithLogTenant(""))
	date, err := types.ParseDateTime(time.Now().Add(-48 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for tenant, app := range map[string]core.App{"alpha": a, "beta": b} {
		entry := &core.Log{Created: date, Message: tenant}
		entry.Id = tenant
		if err := app.AuxSave(entry); err != nil {
			t.Fatal(err)
		}
		app.Logger().Info(tenant)
		flushTestLogs(t, app)
	}
	checkLogs := func(app core.App, tenant string, want int) {
		t.Helper()
		var rows []*core.Log
		if err := app.LogQuery().All(&rows); err != nil || len(rows) != want {
			t.Fatalf("%s: got %d logs, want %d: %v", tenant, len(rows), want, err)
		}
		for _, row := range rows {
			if tenant != "" && row.Message != tenant {
				t.Errorf("%s read %q", tenant, row.Message)
			}
		}
		stats, err := app.LogsStats(nil)
		if err != nil {
			t.Fatal(err)
		}
		total := 0
		for _, s := range stats {
			total += s.Total
		}
		if total != want {
			t.Errorf("%s: stats total %d, want %d", tenant, total, want)
		}
	}
	checkLogs(a, "alpha", 2)
	checkLogs(b, "beta", 2)
	checkLogs(all, "", 4)
	for other, app := range map[string]core.App{"beta": a, "alpha": b} {
		if _, err := app.FindLogById(other); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("foreign log lookup: %v", err)
		}
	}
	old, err := b.FindLogById("beta")
	if err != nil {
		t.Fatal(err)
	}
	old.Message = "changed"
	if err := a.AuxSave(old); err != nil {
		t.Fatal(err)
	}
	if err := a.AuxDelete(old); err != nil {
		t.Fatal(err)
	}
	if err := a.DeleteOldLogs(time.Now().Add(-24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	checkLogs(a, "alpha", 1)
	checkLogs(b, "beta", 2)

	router, err := newTestRouter(a)
	if err != nil {
		t.Fatal(err)
	}
	mux, err := router.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	user := createTestUser(t, a, mustCollection(t, a, core.CollectionNameSuperusers), a.Settings().Meta.SenderAddress)
	token, err := user.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path string, want int) string {
		t.Helper()
		req, rec := newTestRequest(method, path)
		req.Header.Set("Authorization", token)
		mux.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	body := request("GET", "/api/logs", 200)
	if strings.Contains(body, "beta") || !strings.Contains(body, "alpha") {
		t.Fatalf("unexpected log list: %s", body)
	}
	var stats []core.LogsStatsItem
	if err := json.Unmarshal([]byte(request("GET", "/api/logs/stats", 200)), &stats); err != nil || len(stats) != 1 || stats[0].Total != 1 {
		t.Fatalf("stats %v: %v", stats, err)
	}
	request("GET", "/api/logs/beta", 404)
	request("DELETE", "/api/logs", 204)
	checkLogs(a, "alpha", 0)
	checkLogs(b, "beta", 2)

	// Reverting all system migrations must only delete this tenant's rows.
	entry := &core.Log{Message: "alpha"}
	entry.Id = "rollback"
	if err := a.AuxSave(entry); err != nil {
		t.Fatal(err)
	}
	runner := core.NewMigrationsRunner(a, core.SystemMigrations)
	if _, err := runner.Down(len(core.SystemMigrations.Items())); err != nil {
		t.Fatal(err)
	}
	if !b.AuxHasTable("_logs") {
		t.Fatal("rollback dropped the shared log table")
	}
	checkLogs(b, "beta", 2)
	if _, err := all.FindLogById(entry.Id); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("rolled back tenant's log still present: %v", err)
	}
}

func TestLogTenantUpgrade(t *testing.T) {
	app := newLogTestApp(t)
	if _, err := app.AuxDB().NewQuery(`ALTER TABLE _logs DROP COLUMN tenant;
		INSERT INTO _logs(message) VALUES ('legacy')`).Execute(); err != nil {
		t.Fatal(err)
	}
	if err := app.RunSystemMigrations(); err != nil {
		t.Fatal(err)
	}
	var ok bool
	err := app.AuxDB().NewQuery(`SELECT tenant = '' AND to_regclass('idx_logs_tenant_created') IS NOT NULL FROM _logs WHERE message='legacy'`).Row(&ok)
	if err != nil || !ok {
		t.Fatalf("legacy log: %v, %v", ok, err)
	}
}

func TestLogTenantSettingsCleanup(t *testing.T) {
	data, aux := "pgpb_data_"+randomSuffix(), "pgpb_logs_"+randomSuffix()
	u := restrictedDatabases(t, data, aux)
	t.Setenv("PGPB_LOG_TENANT", "alpha")
	newApp := func(opts ...Option) *pocketbase.PocketBase {
		t.Helper()
		opts = append(opts, WithDataDBName(data), WithAuxDBName(aux),
			WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir()}))
		app := NewWithPostgres(u.String(), opts...)
		t.Cleanup(func() { shutdownTestApp(app) })
		return app
	}
	all := newApp(WithLogTenant(""))
	if err := all.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	alpha := newApp()
	db := closingTestDB(t, u.String(), aux)
	logs := all.Settings().Logs
	now := types.NowDateTime()
	old := now.AddDate(0, 0, -logs.MaxDays-1)

	// Each row matches just one reason for deletion, or neither. Read the
	// whole table so the tenant filter cannot hide an unintended deletion.
	check := func(action string, run func() error, want string) {
		t.Helper()
		for _, tenant := range []string{"alpha", "beta"} {
			_, err := db.Exec(`INSERT INTO _logs (id, tenant, created, level) VALUES
				($1 || '_expired', $1, $2, $4),
				($1 || '_low',     $1, $3, $5),
				($1 || '_keep',    $1, $3, $4)
				ON CONFLICT (id) DO NOTHING`, tenant, old.String(), now.String(), logs.MinLevel, logs.MinLevel-1)
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := run(); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		var got string
		err := db.QueryRow(`SELECT string_agg(id, ',' ORDER BY id) FROM _logs WHERE tenant IN ('alpha','beta')`).Scan(&got)
		if err != nil || got != want {
			t.Errorf("%s: remaining logs %q, want %q: %v", action, got, want, err)
		}
	}
	const scoped = "alpha_keep,beta_expired,beta_keep,beta_low"
	check("bootstrap", alpha.Bootstrap, scoped)
	check("reload", alpha.ReloadSettings, scoped)
	check("unscoped reload", all.ReloadSettings, "alpha_keep,beta_keep")
}
