package pgpb

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// getTestPostgresURL returns a PostgreSQL connection string for testing.
// It has no default: without PG_TEST_URL the test stops.
func getTestPostgresURL(t *testing.T) string {
	t.Helper()
	u := os.Getenv("PG_TEST_URL")
	if u == "" {
		t.Fatal("PG_TEST_URL must name a dedicated disposable PostgreSQL server")
	}
	return u
}

func TestPostgresDBConnect_ValidURL(t *testing.T) {
	pgURL := getTestPostgresURL(t)

	connectFunc := PostgresDBConnect(pgURL)
	if connectFunc == nil {
		t.Fatal("PostgresDBConnect returned nil")
	}

	dbName := "pgpb_test_valid_url_" + randomSuffix()
	defer dropTestDB(t, pgURL, dbName)

	db, err := connectFunc(dbName)
	if err != nil {
		t.Fatalf("connectFunc failed: %v", err)
	}
	defer db.Close()

	// Verify it's a PostgreSQL connection (PgsqlBuilder)
	if db == nil {
		t.Fatal("returned db is nil")
	}

	// Verify we can ping
	if err := db.DB().Ping(); err != nil {
		t.Fatalf("ping failed: %v", err)
	}
}

func TestPostgresDBConnect_AutoCreateDB(t *testing.T) {
	pgURL := getTestPostgresURL(t)

	connectFunc := PostgresDBConnect(pgURL)

	dbName := "pgpb_test_autocreate_" + randomSuffix()

	db, err := connectFunc(dbName)
	if err != nil {
		t.Fatalf("connectFunc failed to auto-create database %q: %v", dbName, err)
	}
	defer func() {
		db.Close()
		// cleanup: drop the test database
		dropTestDB(t, pgURL, dbName)
	}()

	if err := db.DB().Ping(); err != nil {
		t.Fatalf("ping failed after auto-create: %v", err)
	}
}

func TestPostgresDBConnect_PoolSizing(t *testing.T) {
	pgURL := getTestPostgresURL(t)

	connectFunc := PostgresDBConnect(pgURL, WithMaxOpenConns(25), WithMaxIdleConns(5))

	dbName := "pgpb_test_pool_" + randomSuffix()
	db, err := connectFunc(dbName)
	if err != nil {
		t.Fatalf("connectFunc failed: %v", err)
	}
	defer func() {
		db.Close()
		dropTestDB(t, pgURL, dbName)
	}()

	stats := db.DB().Stats()
	if stats.MaxOpenConnections != 25 {
		t.Errorf("expected MaxOpenConnections=25, got %d", stats.MaxOpenConnections)
	}
}

func TestPostgresDBConnect_InvalidScheme(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Error("expected panic on invalid scheme, got none")
		}
	}()

	PostgresDBConnect("mysql://localhost:3306/test")
}

func TestPostgresConnectionURL_DefaultsToDescribeExec(t *testing.T) {
	baseURL, err := url.Parse("postgres://user:pass@example.test:5432/source?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}

	actual := postgresConnectionURL(baseURL, "pb_data")
	if actual.Path != "/pb_data" {
		t.Fatalf("expected database path /pb_data, got %q", actual.Path)
	}
	if got := actual.Query().Get("default_query_exec_mode"); got != "describe_exec" {
		t.Fatalf("expected describe_exec default, got %q", got)
	}
	if got := actual.Query().Get("sslmode"); got != "disable" {
		t.Fatalf("expected existing query parameters to remain, got sslmode %q", got)
	}
}

func TestPostgresConnectionURL_PreservesExplicitQueryMode(t *testing.T) {
	baseURL, err := url.Parse("postgres://user:pass@example.test:5432/source?default_query_exec_mode=cache_statement&sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}

	actual := postgresConnectionURL(baseURL, "pb_auxiliary")
	if got := actual.Query().Get("default_query_exec_mode"); got != "cache_statement" {
		t.Fatalf("expected explicit query mode to remain, got %q", got)
	}
}

func TestPostgresDBConnect_SchemaChangeDoesNotBreakAuthLookup(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	dbName := "pgpb_test_auth_shape_" + randomSuffix()
	connect := PostgresDBConnect(pgURL, WithMaxOpenConns(1), WithMaxIdleConns(1))
	db, err := connect(dbName)
	if err != nil {
		t.Fatalf("connect database: %v", err)
	}
	defer func() {
		db.Close()
		dropTestDB(t, pgURL, dbName)
	}()

	if _, err := db.DB().Exec(`CREATE TABLE users (id text PRIMARY KEY, email text NOT NULL)`); err != nil {
		t.Fatalf("create users table: %v", err)
	}
	if _, err := db.DB().Exec(`INSERT INTO users (id, email) VALUES ('user-1', 'person@example.test')`); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	lookup := func() error {
		rows, queryErr := db.DB().Query(`SELECT "users".* FROM "users" WHERE "users"."id" = $1 LIMIT 1`, "user-1")
		if queryErr != nil {
			return queryErr
		}
		defer rows.Close()
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return err
			}
			return fmt.Errorf("auth-shaped lookup returned no user")
		}
		return rows.Err()
	}
	if err := lookup(); err != nil {
		t.Fatalf("initial auth-shaped lookup: %v", err)
	}

	// This mirrors an application migration which changes the users SELECT * result
	// shape after PocketBase has already loaded an authentication record.
	if _, err := db.DB().Exec(`ALTER TABLE users ADD COLUMN profile jsonb`); err != nil {
		t.Fatalf("migrate users table: %v", err)
	}
	if err := lookup(); err != nil {
		t.Fatalf("auth-shaped lookup after schema migration: %v", err)
	}
}

func TestPostgresDBConnect_ReusesExistingDB(t *testing.T) {
	pgURL := getTestPostgresURL(t)

	connectFunc := PostgresDBConnect(pgURL)
	dbName := "pgpb_test_reuse_" + randomSuffix()

	// First connection creates the DB
	db1, err := connectFunc(dbName)
	if err != nil {
		t.Fatalf("first connect failed: %v", err)
	}
	db1.Close()

	// Second connection reuses it
	db2, err := connectFunc(dbName)
	if err != nil {
		t.Fatalf("second connect failed: %v", err)
	}
	defer func() {
		db2.Close()
		dropTestDB(t, pgURL, dbName)
	}()

	if err := db2.DB().Ping(); err != nil {
		t.Fatalf("ping failed on reuse: %v", err)
	}
}

// helpers

func randomSuffix() string {
	// simple timestamp-based suffix for test isolation
	return fmt.Sprintf("%d", time.Now().UnixNano()%100000)
}

func dropTestDB(t *testing.T, baseURL string, dbName string) {
	t.Helper()
	u, err := url.Parse(baseURL)
	if err != nil {
		t.Logf("warning: could not parse URL for cleanup: %v", err)
		return
	}
	u.Path = "/postgres"
	adminDB, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Logf("warning: could not connect for cleanup: %v", err)
		return
	}
	defer adminDB.Close()

	// Force disconnect other clients
	adminDB.Exec(fmt.Sprintf(`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '%s' AND pid <> pg_backend_pid()`, dbName))
	_, err = adminDB.Exec(fmt.Sprintf(`DROP DATABASE IF EXISTS "%s"`, dbName))
	if err != nil {
		t.Logf("warning: failed to drop test database %q: %v", dbName, err)
	}
}
