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

	"github.com/jackc/pgx/v5/pgconn"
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
	app := pgpb.NewWithPostgres(o.URL, pgpb.WithDataDBName(o.DataDB), pgpb.WithAuxDBName(o.AuxDB), pgpb.WithLogTenant(o.LogTenant),
		pgpb.WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: filepath.Dir(o.StorageDir), DefaultEncryptionEnv: encryptionEnv}))
	defer stopApp(app)
	check(t, app.Bootstrap())
	var ok bool
	check(t, app.DB().NewQuery(`SELECT NOT (rolsuper OR rolcreatedb OR rolcreaterole) FROM pg_roles WHERE rolname=current_user`).Row(&ok))
	if !ok {
		t.Fatal("unexpected role privileges")
	}
	if create {
		seed(t, app, true)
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

func execTarget(t *testing.T, o Options, aux bool, statements ...string) {
	t.Helper()
	tx, closeDB, err := o.postgres(t.Context(), aux, false)
	check(t, err)
	defer closeDB()
	for _, stmt := range statements {
		_, err = tx.ExecContext(t.Context(), stmt)
		check(t, err)
	}
	check(t, tx.Commit())
}

func checkUnrelatedTable(t *testing.T, file string, dst Options, table string, aux bool) {
	t.Helper()
	execTarget(t, dst, aux, "CREATE TABLE "+table+" (marker TEXT)", "INSERT INTO "+table+" VALUES ('keep')")
	for _, force := range []bool{false, true} {
		dst.Force = force
		err := Import(t.Context(), file, dst)
		if err == nil || !force && !errors.Is(err, ErrNotEmpty) || force && !strings.Contains(err.Error(), "refusing to replace") {
			t.Fatalf("unexpected result for %s with force=%t: %v", table, force, err)
		}
		tx, closeDB, err := dst.postgres(t.Context(), aux, true)
		check(t, err)
		var marker string
		err = tx.QueryRow("SELECT marker FROM " + table).Scan(&marker)
		closeDB()
		check(t, err)
		if marker != "keep" {
			t.Fatalf("unrelated %s was changed", table)
		}
	}
}

func checkPartialIndex(t *testing.T, dst Options) {
	t.Helper()
	tx, closeDB, err := dst.postgres(t.Context(), false, false)
	check(t, err)
	defer closeDB()
	_, err = tx.Exec(`INSERT INTO articles (title) VALUES (';'), (';')`)
	check(t, err)
	_, err = tx.Exec(`INSERT INTO articles (title) VALUES ('first')`)
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != "23505" || pg.ConstraintName != "idx_articles_title" {
		t.Fatalf("expected partial uniqueness violation: %v", err)
	}
}

func checkFailedExports(t *testing.T, src Options) {
	t.Helper()
	output := filepath.Join(t.TempDir(), "backup.zip")
	check(t, os.WriteFile(output, []byte("original"), 0600))
	for _, test := range []struct{ update, want string }{
		{"amount=1.2345678901234567890123456789", "without loss"},
		{`amount=123.125, tiny='{"overflow":true}'`, "MaxSize"},
	} {
		execTarget(t, src, false, "UPDATE articles SET "+test.update+" WHERE title='first'")
		if err := Export(t.Context(), output, src); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("expected %q, got %v", test.want, err)
		}
		data, err := os.ReadFile(output)
		check(t, err)
		if string(data) != "original" {
			t.Fatal("published a lossy archive")
		}
	}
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
		check(t, Options{}.extract(ctx, file, dir, true))
		sqlite(t, dir, digest, o.IncludeLogs)
		return file
	}
	t.Run("tenant CLI round trip", func(t *testing.T) {
		src, dst := newTarget(t), newTarget(t)
		src.LogTenant, dst.LogTenant = "alpha", "alpha"
		sum := checkPG(t, src, true)
		execTarget(t, src, true, `INSERT INTO _logs(tenant,message) VALUES ('beta','private')`)
		bin, file := filepath.Join(t.TempDir(), "backup"), filepath.Join(t.TempDir(), "backup.zip")
		build := exec.CommandContext(ctx, "go", "build", "-tags", "postgres,no_default_driver", "-o", bin, "../cmd/pgpb-backup")
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build CLI: %v: %s", err, out)
		}
		run := func(o Options, args ...string) {
			t.Helper()
			args = append(args, "--data-db", o.DataDB, "--aux-db", o.AuxDB, "--storage-dir", o.StorageDir,
				"--include-logs", "--log-tenant", o.LogTenant)
			cmd := exec.CommandContext(ctx, bin, args...)
			cmd.Env = append(os.Environ(), "PG_URL="+o.URL)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("CLI: %v: %s", err, out)
			}
		}
		t.Run("S3 error output", func(t *testing.T) {
			cmd := exec.CommandContext(ctx, bin, "export", "--data-db", src.DataDB, "--output", file, "--s3")
			cmd.Env = append(os.Environ(), "PG_URL="+src.URL, "PB_S3_ENDPOINT="+failingS3(t).URL,
				"PB_S3_BUCKET=files", "PB_S3_REGION=region", "PB_S3_ACCESS_KEY=key",
				"PB_S3_SECRET="+errorMarker, "PB_S3_FORCE_PATH_STYLE=true")
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), "cannot list S3") || strings.Contains(string(out), errorMarker) {
				t.Fatal("expected only a redacted S3 list error on the command line")
			}
		})
		run(src, "export", "--output", file)
		dir := t.TempDir()
		check(t, Options{}.extract(ctx, file, dir, true))
		sqlite(t, dir, sum, true)
		db, err := sqliteDB(ctx, filepath.Join(dir, "auxiliary.db"), true)
		check(t, err)
		defer db.Close()
		var ok bool
		check(t, db.QueryRow(`SELECT count(*)=1 AND NOT EXISTS
			(SELECT 1 FROM pragma_table_info('_logs') WHERE name='tenant') FROM _logs`).Scan(&ok))
		if !ok {
			t.Fatal("tenant metadata or another tenant's logs in SQLite archive")
		}

		run(dst, "import", "--input", file)
		execTarget(t, dst, true, `INSERT INTO _logs(tenant,message) VALUES ('beta','keep'), ('alpha','replace')`)
		run(dst, "import", "--input", file, "--force")
		tx, closeDB, err := dst.postgres(ctx, true, true)
		check(t, err)
		defer closeDB()
		check(t, tx.QueryRow(`SELECT count(*)=2 AND count(*) FILTER (WHERE tenant='alpha' AND message='ready')=1
			AND count(*) FILTER (WHERE tenant='beta' AND message='keep')=1 FROM _logs`).Scan(&ok))
		if !ok || checkPG(t, dst, false) != sum {
			t.Fatal("scoped restore changed another tenant or lost data")
		}
	})
	t.Run("oversized field", func(t *testing.T) {
		field := strings.Repeat("x", 64)
		t.Setenv("BACKUP_TEST_LONG_FIELD", field)
		dir := t.TempDir()
		sqlite(t, dir, "", false)
		err := Import(ctx, filepath.Join(dir, "backups", "native.zip"), newTarget(t))
		if err == nil || !strings.Contains(err.Error(), field) || !strings.Contains(err.Error(), "max_identifier_length") {
			t.Fatalf("expected explicit field length error, got %v", err)
		}
	})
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
		check(t, tx.QueryRowContext(ctx, "SELECT count(*) FROM _migrations WHERE file IN ($1,$2,$3)", overlayMigrations[0], overlayMigrations[1], overlayMigrations[2]).Scan(&count))
		closeDB()
		if count != len(overlayMigrations) {
			t.Fatal("overlay migrations missing before startup")
		}
		if checkPG(t, dst, false) != sum {
			t.Fatal("PostgreSQL roundtrip changed values")
		}
		src.IncludeLogs = false
		src.AuxDB = "unused"
		export(t, src, sum)
		checkFailedExports(t, src)
	})
	t.Run("SQLite to PostgreSQL and SQLite", func(t *testing.T) {
		dir := t.TempDir()
		sqlite(t, dir, "", true)
		sum, err := os.ReadFile(filepath.Join(dir, "digest"))
		check(t, err)
		file := filepath.Join(dir, "backups", "native.zip")
		for _, table := range []string{"_migrations", "_logs"} {
			t.Run("unrelated "+table, func(t *testing.T) {
				checkUnrelatedTable(t, file, newTarget(t), table, table == "_logs")
			})
		}
		dst := newTarget(t)
		old := checkPG(t, dst, true)
		for _, table := range []string{"_migrations", "_params", "_collections", "_logs"} {
			t.Run("collision with "+table, func(t *testing.T) {
				aux := table == "_logs"
				execTarget(t, dst, aux, "ALTER TABLE "+table+" RENAME TO previous")
				defer execTarget(t, dst, aux, "DROP TABLE "+table, "ALTER TABLE previous RENAME TO "+table)
				checkUnrelatedTable(t, file, dst, table, aux)
			})
		}
		if err := Import(ctx, file, dst); !errors.Is(err, ErrNotEmpty) {
			t.Fatalf("expected non-empty refusal: %v", err)
		}
		if checkPG(t, dst, false) != old {
			t.Fatal("refusal changed existing data")
		}
		dst.Force = true
		t.Run("unrelated migration history", func(t *testing.T) {
			execTarget(t, dst, false, "ALTER TABLE _migrations RENAME TO previous",
				"CREATE TABLE _migrations (LIKE previous INCLUDING ALL)", "INSERT INTO _migrations VALUES ('other',1)")
			defer execTarget(t, dst, false, "DROP TABLE _migrations", "ALTER TABLE previous RENAME TO _migrations")
			if err := Import(t.Context(), file, dst); err == nil || !strings.Contains(err.Error(), "refusing to replace _migrations") {
				t.Fatalf("unexpected migration check: %v", err)
			}
		})
		execTarget(t, dst, false, "ALTER INDEX idx_articles_title RENAME TO previous_title",
			"CREATE TABLE independent (title TEXT)", "CREATE INDEX idx_articles_title ON independent (title)")
		err = Import(ctx, file, dst)
		var collision *pgconn.PgError
		if !errors.As(err, &collision) || collision.Code != "42P07" || !strings.Contains(err.Error(), "idx_articles_title") {
			t.Fatalf("index collision did not abort restore: %v", err)
		}
		execTarget(t, dst, false, "DROP TABLE independent", "ALTER INDEX previous_title RENAME TO idx_articles_title")
		if checkPG(t, dst, false) != old {
			t.Fatal("index collision changed target")
		}
		// Fail after dropping and recreating tables. The old data and logs
		// must still be usable after both transactions roll back.
		broken := t.TempDir()
		check(t, Options{}.extract(ctx, file, broken, false))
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
		checkPartialIndex(t, dst)
		logs, closeDB, err := dst.postgres(ctx, true, true)
		check(t, err)
		var message string
		err = logs.QueryRow(`SELECT message FROM _logs WHERE id='long12345678901'`).Scan(&message)
		closeDB()
		check(t, err)
		if message != longMessage() {
			t.Fatal("long log message changed")
		}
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
