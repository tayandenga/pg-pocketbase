package pgpb

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// Discover installed objects independently of the transfer list. pgcrypto's
// own functions have no overlay marker and must stay with the extension.
func checkShimOwners(t *testing.T, db *sql.DB, schema, owner string) {
	t.Helper()
	var functions, operators int
	var wrong string
	err := db.QueryRow(`
		WITH shims AS (
			SELECT 'function' AS kind, p.oid::regprocedure::text AS signature, p.proowner AS owner
			FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
			WHERE n.nspname = $1 AND obj_description(p.oid, 'pg_proc') LIKE 'pgpb:%'
			UNION ALL
			SELECT 'operator', o.oid::regoperator::text, o.oprowner
			FROM pg_operator o JOIN pg_namespace n ON n.oid = o.oprnamespace
			WHERE n.nspname = $1 AND o.oprname = '='
		)
		SELECT count(*) FILTER (WHERE kind = 'function'), count(*) FILTER (WHERE kind = 'operator'),
			coalesce(string_agg(signature, ', ') FILTER (WHERE pg_get_userbyid(owner) <> $2), '')
		FROM shims`, schema, owner).Scan(&functions, &operators, &wrong)
	if err != nil || functions != 15 || operators != 4 || wrong != "" {
		t.Fatalf("%s: got %d functions, %d operators, not owned by %q: %s (%v)", schema, functions, operators, owner, wrong, err)
	}
}

func TestTransferShimOwnership(t *testing.T) {
	name := "pgpb_ownership_" + randomSuffix()
	bootstrap := restrictedDatabases(t)
	runtime := restrictedDatabases(t, name)
	owner := runtime.User.Username()
	server := getTestPostgresURL(t)
	if _, err := adminDB(t, server).Exec("GRANT " + quoteIdent(owner) + " TO " + quoteIdent(bootstrap.User.Username())); err != nil {
		t.Fatal(err)
	}
	if err := BootstrapFunctions(bootstrap.String(), name); err != nil {
		t.Fatal(err)
	}
	db := closingTestDB(t, runtime.String(), name)
	checkShimOwners(t, db, "public", bootstrap.User.Username())

	// Force bootstrap to replace both a database-specific and a static shim.
	installer := closingTestDB(t, bootstrap.String(), name)
	if _, err := installer.Exec(`COMMENT ON FUNCTION randomblob(integer) IS 'pgpb:old';
		COMMENT ON FUNCTION hex(bytea) IS 'pgpb:old'`); err != nil {
		t.Fatal(err)
	}
	var pgErr *pgconn.PgError
	if err := BootstrapFunctions(runtime.String(), name); !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("runtime bootstrap before transfer: got %v, want insufficient privilege", err)
	}

	// dbName takes precedence over both the URL path and query.
	bootstrap.Path = "/unused"
	raw := withQueryParam(t, bootstrap.String(), "dbname", "unused")
	// A failure on an operator must roll back earlier function changes.
	admin := closingTestDB(t, server, name)
	const alter = "ALTER OPERATOR public.=(text, json) OWNER TO "
	if _, err := admin.Exec(alter + "CURRENT_USER"); err != nil {
		t.Fatal(err)
	}
	if err := TransferShimOwnership(t.Context(), raw, name, owner); !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("transfer of another role's operator: got %v, want insufficient privilege", err)
	}
	if _, err := admin.Exec(alter + quoteIdent(bootstrap.User.Username())); err != nil {
		t.Fatal(err)
	}
	checkShimOwners(t, db, "public", bootstrap.User.Username())
	if err := TransferShimOwnership(t.Context(), raw, name, owner); err != nil {
		t.Fatal(err)
	}
	checkShimOwners(t, db, "public", owner)
	if err := BootstrapFunctions(runtime.String(), name); err != nil {
		t.Fatalf("runtime bootstrap after transfer: %v", err)
	}
	var replaced bool
	err := db.QueryRow(`SELECT obj_description('randomblob(integer)'::regprocedure, 'pg_proc') <> 'pgpb:old'
		AND obj_description('hex(bytea)'::regprocedure, 'pg_proc') <> 'pgpb:old'
		AND length(randomblob(8)) = 8 AND hex('A'::bytea) = '41'`).Scan(&replaced)
	if err != nil || !replaced {
		t.Fatalf("runtime did not update both functions: %v", err)
	}
	forbidDDL(t, server, name)
	if err := TransferShimOwnership(t.Context(), raw, name, owner); err != nil {
		t.Fatalf("repeat transfer: %v", err)
	}
}

func TestTransferShimOwnershipSchema(t *testing.T) {
	name := "pgpb_ownership_" + randomSuffix()
	runtime := restrictedDatabases(t, name)
	server := getTestPostgresURL(t)
	db := closingTestDB(t, server, name)
	const schema = `App, "Extra"`
	if _, err := db.Exec("CREATE SCHEMA " + quoteIdent(schema) + " AUTHORIZATION " + quoteIdent(runtime.User.Username())); err != nil {
		t.Fatal(err)
	}
	scoped := withQueryParam(t, server, "search_path", quoteIdent(schema))
	for _, raw := range []string{server, scoped} {
		if err := BootstrapFunctions(raw, name); err != nil {
			t.Fatal(err)
		}
	}
	// The same name with an unrelated argument type is not a shim.
	if _, err := db.Exec("CREATE FUNCTION " + quoteIdent(schema) + `.hex(text) RETURNS text LANGUAGE sql RETURN $1`); err != nil {
		t.Fatal(err)
	}
	raw := withQueryParam(t, server, "search_path", quoteIdent(schema)+", public")
	holder, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	if _, err := holder.Exec("SELECT pg_advisory_xact_lock($1)", bootstrapLockID^hashJobID(schema)); err != nil {
		t.Fatal(err)
	}
	var pgErr *pgconn.PgError
	locked := withQueryParam(t, raw, "lock_timeout", "100ms")
	if err := TransferShimOwnership(t.Context(), locked, name, runtime.User.Username()); !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("expected transfer to wait for the schema bootstrap lock, got %v", err)
	}
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := TransferShimOwnership(t.Context(), raw, name, runtime.User.Username()); err != nil {
		t.Fatal(err)
	}
	var installer string
	if err := db.QueryRow("SELECT current_user").Scan(&installer); err != nil {
		t.Fatal(err)
	}
	checkShimOwners(t, db, schema, runtime.User.Username())
	checkShimOwners(t, db, "public", installer)
	var untouched bool
	err = db.QueryRow(`SELECT pg_get_userbyid(proowner) = current_user FROM pg_proc WHERE oid = to_regprocedure($1)`,
		quoteIdent(schema)+".hex(text)").Scan(&untouched)
	if err != nil || !untouched {
		t.Fatalf("unrelated overload changed: %v", err)
	}
}

func TestTransferShimOwnershipEmpty(t *testing.T) {
	name := "pgpb_empty_" + randomSuffix()
	u := restrictedDatabases(t, name)
	server := getTestPostgresURL(t)
	forbidDDL(t, server, name)
	if err := TransferShimOwnership(t.Context(), u.String(), name, u.User.Username()); err != nil {
		t.Fatalf("empty database: %v", err)
	}
	err := TransferShimOwnership(t.Context(), u.String(), name, "pgpb_missing_"+randomSuffix())
	if err == nil || !strings.Contains(err.Error(), "owner") || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("missing role: %v", err)
	}
	missing := "pgpb_missing_" + randomSuffix()
	defer dropTestDB(t, server, missing)
	err = TransferShimOwnership(t.Context(), server, missing, u.User.Username())
	if err == nil || !strings.Contains(err.Error(), "dbName") {
		t.Fatalf("missing database: %v", err)
	}
	var created bool
	if err := adminDB(t, server).QueryRow("SELECT EXISTS (SELECT FROM pg_database WHERE datname = $1)", missing).Scan(&created); err != nil || created {
		t.Fatalf("missing database created=%v: %v", created, err)
	}
}

func TestTransferShimOwnershipValidation(t *testing.T) {
	const malformed = "postgres://user:secret@%"
	check := func(raw, name, owner, parameter string) {
		t.Helper()
		err := TransferShimOwnership(t.Context(), raw, name, owner)
		if err == nil || !strings.Contains(err.Error(), parameter) || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "://") {
			t.Errorf("expected a safe %s error, got %v", parameter, err)
		}
	}
	for _, invalid := range []string{"", strings.Repeat("ö", 32), "a\x00b", "\xff"} {
		check(malformed, "test", invalid, "owner")
		check(malformed, invalid, "test", "dbName")
	}
	for _, invalid := range []string{"", "secret", malformed} {
		check(invalid, "test", "test", "connString")
	}
}
