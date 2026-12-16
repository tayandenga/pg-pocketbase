//go:build postgres

package pgbackup

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/tools/security"
	"github.com/tayandenga/pg-pocketbase/pgpb"
)

// Only setup and cleanup have administrative privileges.
func newTarget(t *testing.T) Options {
	t.Helper()
	raw := os.Getenv("PG_TEST_URL")
	if raw == "" {
		t.Fatal("PG_TEST_URL must name a disposable PostgreSQL server")
	}
	u, err := url.Parse(raw)
	check(t, err)
	u.Path = "/postgres"
	admin, err := sql.Open("pgx", u.String())
	check(t, err)
	t.Cleanup(func() { admin.Close() })
	role := "backup_" + strings.ToLower(security.RandomString(12))
	pass := security.RandomString(32)
	_, err = admin.Exec("CREATE ROLE " + quote(role) + " LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD '" + pass + "'")
	check(t, err)
	t.Cleanup(func() { _, err := admin.Exec("DROP ROLE " + quote(role)); check(t, err) })
	for _, name := range []string{role + "_data", role + "_aux"} {
		_, err := admin.Exec("CREATE DATABASE " + quote(name) + " OWNER " + quote(role))
		check(t, err)
		t.Cleanup(func() { _, err := admin.Exec("DROP DATABASE " + quote(name) + " WITH (FORCE)"); check(t, err) })
	}
	u.User = url.UserPassword(role, pass)
	u.Path = ""
	return Options{URL: u.String(), DataDB: role + "_data", AuxDB: role + "_aux", IncludeLogs: true, StorageDir: filepath.Join(t.TempDir(), "storage")}
}

func checkPG(t *testing.T, o Options, create bool) string {
	t.Helper()
	app := pgpb.NewWithPostgres(o.URL, pgpb.WithDataDBName(o.DataDB), pgpb.WithAuxDBName(o.AuxDB),
		pgpb.WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: filepath.Dir(o.StorageDir), DefaultEncryptionEnv: encryptionEnv}))
	defer stopApp(app)
	check(t, app.Bootstrap())
	var ok bool
	check(t, app.DB().NewQuery(`SELECT NOT (rolsuper OR rolcreatedb OR rolcreaterole) FROM pg_roles WHERE rolname=current_user`).Row(&ok))
	if !ok {
		t.Fatal("unexpected role privileges")
	}
	if create {
		seed(t, app)
	}
	check(t, app.DB().NewQuery(`SELECT count(*)=10 FROM information_schema.columns WHERE table_schema=current_schema() AND (
		(table_name='_params' AND column_name='value' AND data_type='text') OR
		(table_name='_collections' AND column_name IN ('fields','indexes','options') AND data_type='jsonb') OR
		(table_name='articles' AND column_name IN ('colors','labels','photos','details','point') AND data_type='jsonb') OR
		(table_name='articles' AND column_name='published' AND data_type='boolean'))`).Row(&ok))
	if !ok {
		t.Fatal("incorrect data schema")
	}
	check(t, app.AuxDB().NewQuery(`SELECT count(*)=1 FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='_logs' AND column_name='data' AND data_type='jsonb'`).Row(&ok))
	if !ok {
		t.Fatal("incorrect log schema")
	}
	return verify(t, app, true, o.IncludeLogs)
}

// Build a standalone test binary with no overlay replace directive, so
// neither the SQLite writer nor the reader can rely on any overlay changes.
func vanilla(t *testing.T) func(*testing.T, string, string, bool) {
	t.Helper()
	dir := t.TempDir()
	version, err := os.ReadFile("../UPSTREAM_VERSION")
	check(t, err)
	mod := filepath.Join(dir, "vanilla.mod")
	check(t, os.WriteFile(mod, fmt.Appendf(nil, "module vanilla\n\ngo 1.27\n\nrequire github.com/pocketbase/pocketbase %s\n", strings.TrimSpace(string(version))), 0600))
	bin := filepath.Join(dir, "sqlite.test")
	cmd := exec.Command("go", "test", "-c", "-race", "-mod=mod", "-modfile="+mod, "-o", bin, "fixture_test.go", "sqlite_test.go")
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile SQLite helper: %v\n%s", err, out)
	}
	return func(t *testing.T, dataDir, digest string, logs bool) {
		t.Helper()
		cmd := exec.Command(bin, "-test.run=^TestSQLiteBackup$")
		cmd.Env = append(os.Environ(), "BACKUP_TEST_DIR="+dataDir, "BACKUP_TEST_DIGEST="+digest, "BACKUP_TEST_LOGS="+strconv.FormatBool(logs))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("SQLite helper: %v\n%s", err, out)
		}
	}
}

func TestPortableBackups(t *testing.T) {
	sqlite := vanilla(t)
	ctx := t.Context()
	export := func(t *testing.T, o Options, digest string) string {
		t.Helper()
		file := filepath.Join(t.TempDir(), "backup.zip")
		check(t, Export(ctx, file, o))
		dir := t.TempDir()
		check(t, extract(ctx, file, dir, true))
		sqlite(t, dir, digest, o.IncludeLogs)
		return file
	}
	t.Run("PostgreSQL to SQLite and PostgreSQL", func(t *testing.T) {
		t.Setenv(encryptionEnv, security.RandomString(32))
		src, dst := newTarget(t), newTarget(t)
		sum := checkPG(t, src, true)
		file := export(t, src, sum)
		same := dst
		same.AuxDB = same.DataDB
		if err := Import(ctx, file, same); err == nil || !strings.Contains(err.Error(), "distinct databases") {
			t.Fatalf("overlapping targets: %v", err)
		}
		check(t, Import(ctx, file, dst))
		tx, closeDB, err := dst.postgres(ctx, false, true)
		check(t, err)
		var count int
		check(t, tx.QueryRowContext(ctx, "SELECT count(*) FROM _migrations WHERE file IN ($1,$2)", overlayMigrations[0], overlayMigrations[1]).Scan(&count))
		closeDB()
		if count != 2 {
			t.Fatal("overlay migrations missing before startup")
		}
		if checkPG(t, dst, false) != sum {
			t.Fatal("PostgreSQL roundtrip changed values")
		}
		src.IncludeLogs = false
		src.AuxDB = "unused"
		export(t, src, sum)
	})
	t.Run("SQLite to PostgreSQL and SQLite", func(t *testing.T) {
		dir := t.TempDir()
		sqlite(t, dir, "", true)
		sum, err := os.ReadFile(filepath.Join(dir, "digest"))
		check(t, err)
		file := filepath.Join(dir, "backups", "native.zip")
		dst := newTarget(t)
		old := checkPG(t, dst, true)
		if err := Import(ctx, file, dst); !errors.Is(err, ErrNotEmpty) {
			t.Fatalf("expected non-empty refusal: %v", err)
		}
		if checkPG(t, dst, false) != old {
			t.Fatal("refusal changed existing data")
		}
		dst.Force = true
		// Fail after dropping and recreating tables. The old data and logs
		// must still be usable after both transactions roll back.
		broken := t.TempDir()
		check(t, extract(ctx, file, broken, false))
		db, err := sqliteDB(ctx, filepath.Join(broken, "data.db"), false)
		check(t, err)
		_, err = db.Exec("DROP TABLE articles")
		check(t, err)
		check(t, db.Close())
		bad := filepath.Join(t.TempDir(), "incomplete.zip")
		check(t, Options{}.writeArchive(ctx, broken, bad))
		if err := Import(ctx, bad, dst); err == nil || !strings.Contains(err.Error(), "articles") {
			t.Fatalf("expected missing collection: %v", err)
		}
		if checkPG(t, dst, false) != old {
			t.Fatal("failed force import changed target")
		}
		explicit := dst
		u, err := url.Parse(dst.URL)
		check(t, err)
		u.Path = "/" + dst.DataDB
		explicit.DataURL = u.String()
		u.Path = "/" + dst.AuxDB
		explicit.AuxURL = u.String()
		explicit.URL = ""
		check(t, Import(ctx, file, explicit))
		if checkPG(t, dst, false) != string(sum) {
			t.Fatal("SQLite import changed values")
		}
		export(t, dst, string(sum))
		dst.IncludeLogs = false
		check(t, Import(ctx, file, dst))
		if checkPG(t, dst, false) != string(sum) {
			t.Fatal("force replacement changed values")
		}
	})
}
