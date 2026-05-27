package pgpb

import (
	"database/sql"
	"net/url"
	"testing"
)

func TestBootstrapFunctions(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	dbName := "pgpb_test_bootstrap_" + randomSuffix()

	// Create the test database first
	connectFunc := PostgresDBConnect(pgURL)
	db, err := connectFunc(dbName)
	if err != nil {
		t.Fatalf("failed to create test db: %v", err)
	}
	db.Close()

	defer dropTestDB(t, pgURL, dbName)

	// Bootstrap the functions
	if err := BootstrapFunctions(pgURL, dbName); err != nil {
		t.Fatalf("BootstrapFunctions failed: %v", err)
	}

	// Connect and verify each function exists
	u, _ := url.Parse(pgURL)
	u.Path = "/" + dbName
	testDB, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatalf("failed to connect for verification: %v", err)
	}
	defer testDB.Close()

	t.Run("hex function", func(t *testing.T) {
		var result string
		err := testDB.QueryRow(`SELECT hex(E'\\xDEADBEEF'::bytea)`).Scan(&result)
		if err != nil {
			t.Fatalf("hex() failed: %v", err)
		}
		if result != "deadbeef" {
			t.Errorf("expected deadbeef, got %q", result)
		}
	})

	t.Run("randomblob function", func(t *testing.T) {
		var length int
		err := testDB.QueryRow(`SELECT octet_length(randomblob(16))`).Scan(&length)
		if err != nil {
			t.Fatalf("randomblob() failed: %v", err)
		}
		if length != 16 {
			t.Errorf("expected 16 bytes, got %d", length)
		}
	})

	t.Run("uuid_generate_v7 function", func(t *testing.T) {
		var uuid string
		err := testDB.QueryRow(`SELECT uuid_generate_v7()::text`).Scan(&uuid)
		if err != nil {
			t.Fatalf("uuid_generate_v7() failed: %v", err)
		}
		if len(uuid) != 36 {
			t.Errorf("expected 36-char UUID, got %q (len %d)", uuid, len(uuid))
		}
		// UUIDv7 has version nibble '7' at position 14
		if uuid[14] != '7' {
			t.Errorf("expected version 7 at position 14, got %c in %q", uuid[14], uuid)
		}
	})

	t.Run("json_valid function", func(t *testing.T) {
		var valid bool
		err := testDB.QueryRow(`SELECT json_valid('{"key": "value"}')`).Scan(&valid)
		if err != nil {
			t.Fatalf("json_valid() failed: %v", err)
		}
		if !valid {
			t.Error("expected valid JSON to return true")
		}

		err = testDB.QueryRow(`SELECT json_valid('not json')`).Scan(&valid)
		if err != nil {
			t.Fatalf("json_valid() with invalid input failed: %v", err)
		}
		if valid {
			t.Error("expected invalid JSON to return false")
		}
	})

	t.Run("json_query_or_null function", func(t *testing.T) {
		var result sql.NullString
		err := testDB.QueryRow(`SELECT json_query_or_null('{"a": [1,2,3]}'::jsonb, '$.a')::text`).Scan(&result)
		if err != nil {
			t.Fatalf("json_query_or_null() failed: %v", err)
		}
		if !result.Valid || result.String != "[1, 2, 3]" {
			t.Errorf("expected [1, 2, 3], got %v", result)
		}
	})

	t.Run("nocase collation", func(t *testing.T) {
		var matches bool
		err := testDB.QueryRow(`SELECT 'Hello' = 'hello' COLLATE "nocase"`).Scan(&matches)
		if err != nil {
			t.Fatalf("nocase collation test failed: %v", err)
		}
		if !matches {
			t.Error("expected case-insensitive match with nocase collation")
		}
	})

	t.Run("strftime function", func(t *testing.T) {
		// Format with explicit time value
		var result string
		err := testDB.QueryRow(`SELECT strftime('%Y-%m-%d', '2026-04-30 12:30:45.123Z')`).Scan(&result)
		if err != nil {
			t.Fatalf("strftime() with time value failed: %v", err)
		}
		if result != "2026-04-30" {
			t.Errorf("expected '2026-04-30', got %q", result)
		}

		// Hourly truncation (same pattern used by LogsStats)
		err = testDB.QueryRow(`SELECT strftime('%Y-%m-%d %H:00:00', '2026-04-30 12:30:45.123Z')`).Scan(&result)
		if err != nil {
			t.Fatalf("strftime() hourly truncation failed: %v", err)
		}
		if result != "2026-04-30 12:00:00" {
			t.Errorf("expected '2026-04-30 12:00:00', got %q", result)
		}

		// Format with no time value (defaults to NOW)
		err = testDB.QueryRow(`SELECT strftime('%Y')`).Scan(&result)
		if err != nil {
			t.Fatalf("strftime() with default NOW failed: %v", err)
		}
		if result != "2026" {
			t.Errorf("expected current year '2026', got %q", result)
		}
	})

	t.Run("json = json and SELECT DISTINCT", func(t *testing.T) {
		// PB generates SELECT DISTINCT on tables with JSON columns.
		// PostgreSQL needs an equality operator + hash class for DISTINCT.
		testDB.Exec(`CREATE TABLE IF NOT EXISTS _test_jsonsel (
			id TEXT PRIMARY KEY,
			data JSON DEFAULT '{}',
			tags JSON DEFAULT '[]'
		)`)
		testDB.Exec(`INSERT INTO _test_jsonsel VALUES ('a', '{"x":1}', '["t1"]') ON CONFLICT DO NOTHING`)
		testDB.Exec(`INSERT INTO _test_jsonsel VALUES ('b', '{"x":2}', '["t2"]') ON CONFLICT DO NOTHING`)

		var count int
		err := testDB.QueryRow(`SELECT COUNT(*) FROM (SELECT DISTINCT * FROM _test_jsonsel) sub`).Scan(&count)
		if err != nil {
			t.Fatalf("SELECT DISTINCT on table with json columns failed: %v", err)
		}
		if count != 2 {
			t.Errorf("expected 2 distinct rows, got %d", count)
		}

		// json = json direct comparison
		var matches bool
		err = testDB.QueryRow(`SELECT '{"a":1}'::json = '{"a":1}'::json`).Scan(&matches)
		if err != nil {
			t.Fatalf("json = json failed: %v", err)
		}
		if !matches {
			t.Error("identical json values should be equal")
		}

		testDB.Exec(`DROP TABLE IF EXISTS _test_jsonsel`)
	})

	t.Run("text = json equality operator", func(t *testing.T) {
		// PB generates JOINs like: roles.id (text) = users.role (json)
		// PostgreSQL has no built-in = operator for (text, json).
		// Our custom operator extracts the JSON scalar as unquoted text.

		// Direct operator test
		var matches bool
		err := testDB.QueryRow(`SELECT 'role1'::text = '"role1"'::json`).Scan(&matches)
		if err != nil {
			t.Fatalf("text = json operator failed: %v", err)
		}
		if !matches {
			t.Error("text = json should match for equal scalar values")
		}

		// Commutator: json = text
		err = testDB.QueryRow(`SELECT '"role1"'::json = 'role1'::text`).Scan(&matches)
		if err != nil {
			t.Fatalf("json = text operator failed: %v", err)
		}
		if !matches {
			t.Error("json = text should match for equal scalar values")
		}

		// Non-match
		err = testDB.QueryRow(`SELECT 'role1'::text = '"role2"'::json`).Scan(&matches)
		if err != nil {
			t.Fatalf("text = json non-match failed: %v", err)
		}
		if matches {
			t.Error("text = json should not match for different values")
		}

		// JOIN simulation (the actual PB pattern)
		testDB.Exec(`CREATE TABLE IF NOT EXISTS _test_roles (id TEXT PRIMARY KEY)`)
		testDB.Exec(`CREATE TABLE IF NOT EXISTS _test_users (id TEXT PRIMARY KEY, role JSON DEFAULT '""')`)
		testDB.Exec(`INSERT INTO _test_roles (id) VALUES ('role1') ON CONFLICT DO NOTHING`)
		testDB.Exec(`INSERT INTO _test_users (id, role) VALUES ('u1', '"role1"') ON CONFLICT DO NOTHING`)

		var count int
		err = testDB.QueryRow(
			`SELECT COUNT(*) FROM _test_users u LEFT JOIN _test_roles r ON r.id = u.role WHERE r.id IS NOT NULL`,
		).Scan(&count)
		if err != nil {
			t.Fatalf("text = json JOIN failed: %v", err)
		}
		if count != 1 {
			t.Errorf("expected 1 joined row, got %d", count)
		}

		testDB.Exec(`DROP TABLE IF EXISTS _test_users`)
		testDB.Exec(`DROP TABLE IF EXISTS _test_roles`)
	})

	t.Run("JSON_EXTRACT function", func(t *testing.T) {
		// Returns jsonb — numeric values are bare, strings are quoted
		var result string

		// Numeric extraction
		err := testDB.QueryRow(`SELECT JSON_EXTRACT('{"status": 200}'::jsonb, '$.status')::text`).Scan(&result)
		if err != nil {
			t.Fatalf("JSON_EXTRACT() numeric failed: %v", err)
		}
		if result != "200" {
			t.Errorf("expected 200, got %q", result)
		}

		// String extraction (jsonb preserves quotes)
		err = testDB.QueryRow(`SELECT JSON_EXTRACT('{"name": "hello"}'::jsonb, '$.name')::text`).Scan(&result)
		if err != nil {
			t.Fatalf("JSON_EXTRACT() string failed: %v", err)
		}
		if result != `"hello"` {
			t.Errorf("expected %q, got %q", `"hello"`, result)
		}

		// Nested path
		err = testDB.QueryRow(`SELECT JSON_EXTRACT('{"data": {"method": "GET"}}'::jsonb, '$.data.method')::text`).Scan(&result)
		if err != nil {
			t.Fatalf("JSON_EXTRACT() nested failed: %v", err)
		}
		if result != `"GET"` {
			t.Errorf("expected %q, got %q", `"GET"`, result)
		}

		// JSON type overload (the _logs.data column is JSON, not JSONB)
		err = testDB.QueryRow(`SELECT JSON_EXTRACT('{"method": "POST"}'::json, '$.method')::text`).Scan(&result)
		if err != nil {
			t.Fatalf("JSON_EXTRACT() json type overload failed: %v", err)
		}
		if result != `"POST"` {
			t.Errorf("expected %q, got %q", `"POST"`, result)
		}

		// Text input overload
		err = testDB.QueryRow(`SELECT JSON_EXTRACT('{"key": "val"}'::text, '$.key')::text`).Scan(&result)
		if err != nil {
			t.Fatalf("JSON_EXTRACT() text overload failed: %v", err)
		}
		if result != `"val"` {
			t.Errorf("expected %q, got %q", `"val"`, result)
		}

		// Comparison with numeric works (the whole point of returning jsonb)
		var matches bool
		err = testDB.QueryRow(`SELECT JSON_EXTRACT('{"status": 404}'::jsonb, '$.status')::jsonb = to_jsonb(404)`).Scan(&matches)
		if err != nil {
			t.Fatalf("JSON_EXTRACT() numeric comparison failed: %v", err)
		}
		if !matches {
			t.Error("jsonb numeric comparison should match")
		}

		// Missing path returns NULL
		var nullResult sql.NullString
		err = testDB.QueryRow(`SELECT JSON_EXTRACT('{"a": 1}'::jsonb, '$.missing')::text`).Scan(&nullResult)
		if err != nil {
			t.Fatalf("JSON_EXTRACT() missing path failed: %v", err)
		}
		if nullResult.Valid {
			t.Errorf("expected NULL for missing path, got %q", nullResult.String)
		}

		// Invalid JSON returns NULL
		err = testDB.QueryRow(`SELECT JSON_EXTRACT('not json'::text, '$.key')::text`).Scan(&nullResult)
		if err != nil {
			t.Fatalf("JSON_EXTRACT() invalid json failed: %v", err)
		}
		if nullResult.Valid {
			t.Errorf("expected NULL for invalid JSON, got %q", nullResult.String)
		}
	})

	t.Run("idempotent re-run", func(t *testing.T) {
		// Running bootstrap again should not error
		if err := BootstrapFunctions(pgURL, dbName); err != nil {
			t.Fatalf("second BootstrapFunctions run failed: %v", err)
		}
	})
}
