// Package pgbackup converts offline PocketBase backups between PostgreSQL
// and the SQLite archive format. Import only trusted backups: collection
// definitions contain SQL for views and indexes.
package pgbackup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/tayandenga/pg-pocketbase/pgpb"
	_ "modernc.org/sqlite"
)

// Options selects existing databases and optional file storage. DataURL and
// AuxURL, when supplied, include a database name and override the base URL.
type Options struct {
	URL, DataURL, AuxURL string
	DataDB, AuxDB        string
	IncludeLogs          bool
	LogTenant            string // Requires IncludeLogs. Empty exports all and imports into the default tenant.
	Force                bool   // Import only
	MaxEntries           int    // Import only, zero is unlimited
	MaxExpandedBytes     int64  // Import only, zero is unlimited
	StorageDir           string
	S3                   *S3Config
}

// ExportOptions and ImportOptions share the existing Options API.
type ExportOptions = Options
type ImportOptions = Options

func (o Options) validate() error {
	if o.LogTenant != "" && !o.IncludeLogs {
		return errors.New("--log-tenant requires --include-logs")
	}
	if strings.ContainsRune(o.LogTenant, 0) {
		return errors.New("invalid log tenant")
	}
	return o.validateStorage()
}

// ErrNotEmpty indicates that Import would replace existing data.
var ErrNotEmpty = errors.New("non-empty PostgreSQL target (use --force to replace PocketBase data)")

func (o Options) postgres(ctx context.Context, aux, snapshot bool) (*sql.Tx, func(), error) {
	explicit, name, fallback := o.DataURL, o.DataDB, "pb_data"
	if aux {
		explicit, name, fallback = o.AuxURL, o.AuxDB, "pb_auxiliary"
	}
	raw := explicit
	if raw == "" {
		raw = o.URL
	}
	// Parse errors and connection errors can contain credentials.
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return nil, nil, errors.New("expected a PostgreSQL URL")
	}
	cfg, err := pgx.ParseConfig(raw)
	if err != nil {
		return nil, nil, errors.New("invalid PostgreSQL connection options")
	}
	if explicit == "" {
		if name == "" {
			name = fallback
		}
		cfg.Database = name
	} else if strings.Trim(u.Path, "/") == "" {
		return nil, nil, errors.New("explicit PostgreSQL URL needs a database name")
	}
	cfg.DefaultQueryExecMode = pgx.QueryExecModeDescribeExec
	db := stdlib.OpenDB(*cfg)
	opts := &sql.TxOptions{}
	if snapshot {
		opts.ReadOnly, opts.Isolation = true, sql.LevelRepeatableRead
	}
	tx, err := db.BeginTx(ctx, opts)
	if err != nil {
		db.Close()
		return nil, nil, errors.New("cannot start PostgreSQL transaction (check connection, permissions and database name)")
	}
	return tx, func() { tx.Rollback(); db.Close() }, nil
}

func sqliteDB(ctx context.Context, file string, readOnly bool) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(file)}
	q := u.Query()
	if readOnly {
		q.Set("mode", "ro")
		q.Set("immutable", "1")
		q.Add("_pragma", "trusted_schema(0)")
		q.Add("_pragma", "query_only(1)")
	}
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if readOnly {
		var result string
		if err := db.QueryRowContext(ctx, "PRAGMA quick_check(1)").Scan(&result); err != nil || result != "ok" {
			db.Close()
			return nil, fmt.Errorf("invalid SQLite file %s", filepath.Base(file))
		}
	}
	return db, nil
}

// Export publishes a complete archive by renaming a temporary file in the
// output directory. Each PostgreSQL database has its own read-only snapshot.
func Export(ctx context.Context, output string, o ExportOptions) error {
	if output == "" {
		return errors.New("output path required")
	}
	if err := o.validate(); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "pgbackup-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	for _, name := range []string{"data.db", "auxiliary.db"} {
		if err := o.exportDB(ctx, filepath.Join(dir, name), name == "auxiliary.db"); err != nil {
			return fmt.Errorf("export %s: %w", name, err)
		}
	}
	return o.writeArchive(ctx, dir, output)
}

func (o Options) exportDB(ctx context.Context, file string, aux bool) error {
	var src *sql.Tx
	if !aux || o.IncludeLogs {
		tx, closeDB, err := o.postgres(ctx, aux, true)
		if err != nil {
			return err
		}
		defer closeDB()
		src = tx
	}
	db, err := sqliteDB(ctx, file, false)
	if err != nil {
		return err
	}
	defer db.Close()
	dst, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer dst.Rollback()
	c := converter{ctx: ctx, dst: dst, logTenant: o.LogTenant}
	if src != nil {
		c.src = src
	}
	if err := c.convert(aux); err != nil {
		return err
	}
	return dst.Commit()
}

// Import restores an archive into existing databases. All schema and row
// changes are transactional within each database. Storage and the two
// commits cannot participate in a single transaction.
func Import(ctx context.Context, input string, o ImportOptions) error {
	if err := o.validate(); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "pgbackup-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := o.extract(ctx, input, dir, o.StorageDir != "" || o.S3 != nil); err != nil {
		return err
	}
	data, err := sqliteDB(ctx, filepath.Join(dir, "data.db"), true)
	if err != nil {
		return err
	}
	defer data.Close()
	var logs *sql.DB
	if o.IncludeLogs {
		path := filepath.Join(dir, "auxiliary.db")
		if _, err := os.Stat(path); err == nil {
			logs, err = sqliteDB(ctx, path, true)
			if err != nil {
				return err
			}
			defer logs.Close()
		} else if !os.IsNotExist(err) || o.LogTenant != "" {
			return err
		}
	}

	main, closeMain, err := o.postgres(ctx, false, false)
	if err != nil {
		return fmt.Errorf("data: %w", err)
	}
	defer closeMain()
	aux, closeAux, err := o.postgres(ctx, true, false)
	if err != nil {
		return fmt.Errorf("auxiliary: %w", err)
	}
	defer closeAux()
	// A second connection to the same database would wait indefinitely
	// for the first transaction's bootstrap lock. Refuse overlapping imports
	// before touching either schema, even when the URLs use different aliases.
	for _, tx := range []*sql.Tx{main, aux} {
		var locked, occupied bool
		err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(hashtext('pgbackup.import')), EXISTS (
			SELECT FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
			WHERE n.nspname !~ '^pg_' AND n.nspname <> 'information_schema'
			AND c.relkind IN ('r','p','v','m','f','S'))`).Scan(&locked, &occupied)
		if err != nil {
			return err
		}
		if !locked {
			return errors.New("import requires two distinct databases with no other import in progress")
		}
		if occupied && !o.Force {
			return ErrNotEmpty
		}
	}
	for _, tx := range []*sql.Tx{main, aux} {
		if err := pgpb.BootstrapFunctionsTx(ctx, tx); err != nil {
			return fmt.Errorf("bootstrap: %w", err)
		}
	}
	c := converter{ctx: ctx, src: data, dst: main, toPG: true, logTenant: o.LogTenant}
	if o.Force {
		if err := c.clearPocketBase(main, aux); err != nil {
			return err
		}
	}
	if err := c.convert(false); err != nil {
		return fmt.Errorf("import data: %w", err)
	}
	c.dst, c.src = aux, nil
	if logs != nil {
		c.src = logs
	}
	if err := c.convert(true); err != nil {
		return fmt.Errorf("import logs: %w", err)
	}
	if err := o.restoreStorage(ctx, dir); err != nil {
		return err
	}
	if err := main.Commit(); err != nil {
		return fmt.Errorf("commit data: %w", err)
	}
	if err := aux.Commit(); err != nil {
		return fmt.Errorf("data committed but auxiliary commit failed: %w", err)
	}
	return nil
}
