package pgpb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// functionShims are the objects that provide SQLite-equivalent functions in
// PostgreSQL. They must exist before any PocketBase migration runs. Each is
// created only when missing or different (see ensureSchema).
var functionShims = []schemaItem{
	// A relation projected by a view can be a JSON scalar. Compare it
	// with a text id in either order, on new and legacy columns.
	functionItem("pgpb_text_eq_json(text, json)", `CREATE OR REPLACE FUNCTION pgpb_text_eq_json(a text, b json) RETURNS boolean AS $fn$
	BEGIN
		RETURN a = (b #>> '{}');
	EXCEPTION WHEN others THEN
		RETURN false;
	END;
	$fn$ LANGUAGE plpgsql IMMUTABLE`),

	functionItem("pgpb_json_eq_text(json, text)", `CREATE OR REPLACE FUNCTION pgpb_json_eq_text(a json, b text) RETURNS boolean AS $fn$
	BEGIN
		RETURN (a #>> '{}') = b;
	EXCEPTION WHEN others THEN
		RETURN false;
	END;
	$fn$ LANGUAGE plpgsql IMMUTABLE`),

	scalarEquality("text", "json", "pgpb_text_eq_json"),
	scalarEquality("json", "text", "pgpb_json_eq_text"),

	functionItem("pgpb_text_eq_jsonb(text, jsonb)", `CREATE OR REPLACE FUNCTION pgpb_text_eq_jsonb(a text, b jsonb) RETURNS boolean AS $fn$
		SELECT a = (b #>> '{}')
	$fn$ LANGUAGE sql IMMUTABLE STRICT`),
	functionItem("pgpb_jsonb_eq_text(jsonb, text)", `CREATE OR REPLACE FUNCTION pgpb_jsonb_eq_text(a jsonb, b text) RETURNS boolean AS $fn$
		SELECT (a #>> '{}') = b
	$fn$ LANGUAGE sql IMMUTABLE STRICT`),
	scalarEquality("text", "jsonb", "pgpb_text_eq_jsonb"),
	scalarEquality("jsonb", "text", "pgpb_jsonb_eq_text"),

	// Case-insensitive collation (SQLite NOCASE equivalent)
	{
		name:    "collation nocase",
		present: exists(`SELECT EXISTS (SELECT 1 FROM pg_collation WHERE collname = 'nocase' AND collnamespace = quote_ident(current_schema())::regnamespace)`),
		apply: execAll(`DO $$ BEGIN
		CREATE COLLATION IF NOT EXISTS "nocase" (
			provider = icu,
			locale = 'und-u-ks-level2',
			deterministic = false
		);
	EXCEPTION WHEN duplicate_object THEN NULL;
	END $$`),
	},

	// hex(bytea) -> text (SQLite built-in)
	functionItem("hex(bytea)", `CREATE OR REPLACE FUNCTION hex(data bytea)
	RETURNS text
	LANGUAGE SQL
	IMMUTABLE
	AS $fn$
		SELECT encode(data, 'hex')
	$fn$`),

	// uuid_generate_v7() -> uuid (RFC 9562 UUIDv7)
	functionItem("uuid_generate_v7()", `CREATE OR REPLACE FUNCTION uuid_generate_v7()
	RETURNS uuid
	AS $fn$
	BEGIN
		RETURN encode(
			set_bit(
				set_bit(
					overlay(uuid_send(gen_random_uuid())
						placing substring(int8send(floor(extract(epoch from clock_timestamp()) * 1000)::bigint) from 3)
						from 1 for 6
					),
					52, 1
				),
				53, 1
			),
			'hex')::uuid;
	END
	$fn$
	LANGUAGE plpgsql
	VOLATILE`),

	// json_valid(text) -> boolean (SQLite built-in)
	functionItem("json_valid(text)", `CREATE OR REPLACE FUNCTION json_valid(text) RETURNS boolean AS $fn$
	BEGIN
		PERFORM $1::jsonb;
		RETURN TRUE;
	EXCEPTION WHEN others THEN
		RETURN FALSE;
	END;
	$fn$ LANGUAGE plpgsql IMMUTABLE`),

	// pg6 used quoted "JSON_EXTRACT"; remove those when an old database still
	// has them. pg7 returned text, pg8 returns jsonb: functionItem replaces a
	// changed definition and drops first only when the return type changed
	// and nothing depends on the function.
	absentFunctionItem(`"JSON_EXTRACT"(jsonb, text)`),
	absentFunctionItem(`"JSON_EXTRACT"(text, text)`),

	// json_extract(jsonb, text) -> jsonb (SQLite JSON_EXTRACT compatibility)
	// PocketBase's SimpleFieldResolver hardcodes JSON_EXTRACT() for data.* filters
	// (e.g., log queries with data.status = 200). This shim translates to PostgreSQL's
	// jsonb path extraction, preserving the JSON type for comparisons.
	functionItem("json_extract(jsonb, text)", `CREATE OR REPLACE FUNCTION json_extract(p_input jsonb, p_path text) RETURNS jsonb AS $fn$
	DECLARE
		pg_path text[];
	BEGIN
		-- Convert SQLite JSON path '$.foo.bar' to PostgreSQL path array {'foo','bar'}
		pg_path := string_to_array(ltrim(p_path, '$.'), '.');
		RETURN p_input #> pg_path;
	EXCEPTION WHEN others THEN
		RETURN NULL;
	END;
	$fn$ LANGUAGE plpgsql IMMUTABLE`),

	// json_extract(json, text) -> jsonb for legacy columns
	functionItem("json_extract(json, text)", `CREATE OR REPLACE FUNCTION json_extract(p_input json, p_path text) RETURNS jsonb AS $fn$
	BEGIN
		RETURN json_extract(p_input::jsonb, p_path);
	EXCEPTION WHEN others THEN
		RETURN NULL;
	END;
	$fn$ LANGUAGE plpgsql IMMUTABLE`),

	// json_extract(text, text) -> jsonb (overload for text columns)
	functionItem("json_extract(text, text)", `CREATE OR REPLACE FUNCTION json_extract(p_input text, p_path text) RETURNS jsonb AS $fn$
	BEGIN
		RETURN json_extract(p_input::jsonb, p_path);
	EXCEPTION WHEN others THEN
		RETURN NULL;
	END;
	$fn$ LANGUAGE plpgsql IMMUTABLE`),

	// json_query_or_null(jsonb, text) -> jsonb (safe JSON path extraction)
	functionItem("json_query_or_null(jsonb, text)", `CREATE OR REPLACE FUNCTION json_query_or_null(p_input jsonb, p_query text) RETURNS jsonb AS $fn$
		SELECT JSON_QUERY(p_input, p_query)
	$fn$ LANGUAGE sql IMMUTABLE`),

	// json_query_or_null(anyelement, text) -> jsonb (polymorphic overload)
	functionItem("json_query_or_null(anyelement, text)", `CREATE OR REPLACE FUNCTION json_query_or_null(p_input anyelement, p_query text) RETURNS jsonb AS $fn$
	BEGIN
		RETURN JSON_QUERY(p_input::text::jsonb, p_query);
	EXCEPTION WHEN others THEN
		RETURN NULL;
	END;
	$fn$ LANGUAGE plpgsql STABLE`),

	// STRICT propagates a missing coordinate before LEAST/GREATEST can
	// discard NULL. Non-numeric field values have no distance either.
	functionItem("pgpb_geo_distance(text, text, text, text)", `CREATE OR REPLACE FUNCTION pgpb_geo_distance(text, text, text, text)
	RETURNS double precision LANGUAGE plpgsql IMMUTABLE STRICT AS $fn$
	DECLARE
		lon_a double precision;
		lat_a double precision;
		lon_b double precision;
		lat_b double precision;
	BEGIN
		lon_a := $1::double precision;
		lat_a := $2::double precision;
		lon_b := $3::double precision;
		lat_b := $4::double precision;
		-- PostgreSQL orders NaN above positive infinity.
		IF GREATEST(abs(lon_a), abs(lat_a), abs(lon_b), abs(lat_b)) >= 'Infinity'::double precision THEN
			RETURN NULL;
		END IF;
		lon_a := radians(lon_a);
		lat_a := radians(lat_a);
		lon_b := radians(lon_b);
		lat_b := radians(lat_b);
		RETURN 6371 * acos(LEAST(1, GREATEST(-1,
			cos(lat_a) * cos(lat_b) * cos(lon_b - lon_a) + sin(lat_a) * sin(lat_b))));
	EXCEPTION WHEN data_exception THEN
		RETURN NULL;
	END;
	$fn$`),

	// strftime(format, time_value) -> text (SQLite strftime compatibility)
	// Translates common SQLite format specifiers to PostgreSQL to_char patterns.
	// SQLite evaluates dates in UTC, so the function pins its own timezone to UTC:
	// values without an offset are read as UTC and the result is formatted in UTC,
	// whatever the server or session timezone is.
	functionItem("strftime(text, text)", `CREATE OR REPLACE FUNCTION strftime(format text, time_value text DEFAULT NULL)
	RETURNS text AS $fn$
	DECLARE
		pg_format text;
		ts timestamptz;
	BEGIN
		IF time_value IS NULL THEN
			ts := NOW();
		ELSE
			ts := time_value::timestamptz;
		END IF;

		pg_format := format;
		pg_format := replace(pg_format, '%Y', 'YYYY');
		pg_format := replace(pg_format, '%m', 'MM');
		pg_format := replace(pg_format, '%d', 'DD');
		pg_format := replace(pg_format, '%H', 'HH24');
		pg_format := replace(pg_format, '%M', 'MI');
		pg_format := replace(pg_format, '%f', 'MS');
		pg_format := replace(pg_format, '%S', 'SS');
		pg_format := replace(pg_format, '%j', 'DDD');
		pg_format := replace(pg_format, '%W', 'IW');
		pg_format := replace(pg_format, '%w', 'D');

		IF pg_format = '%s' THEN
			RETURN floor(extract(epoch FROM ts))::text;
		END IF;

		RETURN to_char(ts, pg_format);
	EXCEPTION WHEN others THEN
		RETURN NULL;
	END;
	$fn$ LANGUAGE plpgsql STABLE SET timezone = 'UTC'`),
}

func scalarEquality(left, right, function string) schemaItem {
	signature := fmt.Sprintf("=(%s,%s)", left, right)
	return schemaItem{
		name:              "operator " + signature,
		operatorSignature: signature,
		// Check the catalog in the current statement snapshot. Concurrent
		// installers can have looked up a missing operator before waiting
		// on the bootstrap lock. A commutator shell has no function yet.
		present: exists(`SELECT EXISTS (
			SELECT FROM pg_operator o JOIN pg_namespace n ON n.oid = o.oprnamespace
			WHERE n.nspname = current_schema() AND o.oprname = '=' AND o.oprcode <> 0
			  AND o.oprleft = $1::text::regtype AND o.oprright = $2::text::regtype
		)`, left, right),
		apply: execAll(fmt.Sprintf(`CREATE OPERATOR = (
			LEFTARG = %s, RIGHTARG = %s, FUNCTION = %s, COMMUTATOR = =
		)`, left, right, function)),
	}
}

// BootstrapFunctions creates all PostgreSQL function shims required by PocketBase.
// This must be called on each database before running migrations.
// If the database does not exist, it will be auto-created.
func BootstrapFunctions(connString string, dbName string) error {
	return bootstrapFunctions(connString, dbName, "")
}

func bootstrapFunctions(connString, dbName, schema string) error {
	u, err := url.Parse(connString)
	if err != nil {
		return fmt.Errorf("pgpb: invalid connection string: %w", err)
	}
	u.Path = "/" + dbName

	db, err := sql.Open("pgx", u.String())
	if err != nil {
		return fmt.Errorf("pgpb: failed to connect to %q: %w", dbName, err)
	}
	defer db.Close()

	// Auto-create database if it doesn't exist
	if pingErr := db.Ping(); pingErr != nil {
		db.Close()
		if reDBNotExist.MatchString(pingErr.Error()) {
			if createErr := createDatabase(u, dbName); createErr != nil {
				return fmt.Errorf("pgpb: failed to auto-create database %q: %w", dbName, createErr)
			}
			db, err = sql.Open("pgx", u.String())
			if err != nil {
				return fmt.Errorf("pgpb: failed to reopen %q after creation: %w", dbName, err)
			}
			defer db.Close()
		} else {
			return fmt.Errorf("pgpb: failed to connect to %q: %w", dbName, pingErr)
		}
	}

	// pgcrypto is database-wide. Serialize its installation separately so
	// concurrent schema owners cannot race on the extension catalog.
	items := []schemaItem{cryptoExtension(schema)}
	lockID := bootstrapLockID
	if schema != "" {
		items = append(items, schemaItem{
			name:    "application schema",
			present: exists("SELECT EXISTS (SELECT FROM pg_namespace WHERE nspname = $1)", schema),
			apply:   execAll("CREATE SCHEMA " + quoteIdent(schema)),
		})
		lockID ^= hashJobID(schema)
	}
	if err := ensureSchema(db, bootstrapLockID, items); err != nil {
		return err
	}
	if schema != "" {
		var active bool
		if err := db.QueryRow("SELECT current_schema() IS NOT DISTINCT FROM $1", schema).Scan(&active); err != nil {
			return err
		}
		if !active {
			return fmt.Errorf("application schema %q is inaccessible", schema)
		}
	}
	shims, err := databaseShims(context.Background(), db)
	if err != nil {
		return err
	}

	// Missing or changed objects are created in one transaction under an
	// advisory lock: instances starting together otherwise race on CREATE OR
	// REPLACE FUNCTION ("tuple concurrently updated"). An unchanged database
	// sees no DDL.
	if err := ensureSchema(db, lockID, shims); err != nil {
		return fmt.Errorf("pgpb: failed to execute function shims: %w", err)
	}

	return nil
}

// bootstrapLockID serializes BootstrapFunctions across instances.
var bootstrapLockID = hashJobID("pgpb_bootstrap_functions")

// BootstrapFunctionsTx installs the PocketBase shims in an existing transaction.
// Use it when the schema and the shims must be committed or rolled back together.
func BootstrapFunctionsTx(ctx context.Context, tx *sql.Tx) error {
	if err := ensureSchemaTx(ctx, tx, bootstrapLockID, []schemaItem{cryptoExtension("")}); err != nil {
		return err
	}
	shims, err := databaseShims(ctx, tx)
	if err != nil {
		return err
	}
	return ensureSchemaTx(ctx, tx, bootstrapLockID, shims)
}

func cryptoExtension(schema string) schemaItem {
	ddl := "CREATE EXTENSION IF NOT EXISTS pgcrypto"
	if schema != "" {
		ddl += " WITH SCHEMA public"
	}
	return schemaItem{
		name:    "extension pgcrypto",
		present: exists("SELECT EXISTS (SELECT FROM pg_extension WHERE extname = 'pgcrypto')"),
		apply:   execAll(ddl),
	}
}

const randomBlobSignature = "randomblob(integer)"

// Bind randomblob to the actual extension namespace without exposing
// tables from that namespace to application queries.
func databaseShims(ctx context.Context, q querier) ([]schemaItem, error) {
	var namespace string
	err := q.QueryRowContext(ctx, `SELECT quote_ident(n.nspname) FROM pg_extension e
		JOIN pg_namespace n ON n.oid = e.extnamespace WHERE e.extname = 'pgcrypto'`).Scan(&namespace)
	if err != nil {
		return nil, err
	}
	randomBlob := functionItem(randomBlobSignature, `CREATE OR REPLACE FUNCTION randomblob(length integer)
		RETURNS bytea LANGUAGE SQL VOLATILE RETURN `+namespace+`.gen_random_bytes(length)`)
	return append([]schemaItem{randomBlob}, functionShims...), nil
}

// TransferShimOwnership gives owner the existing shim functions and operators
// in the current schema of dbName. The connecting role must own the objects
// and be able to SET ROLE to owner. No database or shims are created.
func TransferShimOwnership(ctx context.Context, connString, dbName, owner string) error {
	if !validPGIdentifier(owner) {
		return errors.New("pgpb: owner must be 1 to 63 UTF-8 bytes without NUL")
	}
	if !validPGIdentifier(dbName) {
		return errors.New("pgpb: dbName must be 1 to 63 UTF-8 bytes without NUL")
	}

	// Parsing and connection errors can contain credentials. Reject malformed
	// query parameters instead of silently losing a search_path option.
	u, err := url.Parse(connString)
	if err != nil || u.Host == "" || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return errors.New("pgpb: connString must be a PostgreSQL URL")
	}
	if _, err := url.ParseQuery(u.RawQuery); err != nil {
		return errors.New("pgpb: invalid connString query")
	}
	cfg, err := pgx.ParseConfig(connString)
	if err != nil {
		return errors.New("pgpb: invalid connString options")
	}
	cfg.Database = dbName
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "3D000" {
			return errors.New("pgpb: dbName does not exist")
		}
		return errors.New("pgpb: cannot connect using connString and dbName")
	}
	defer conn.Close(context.Background())

	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		var schema string
		if err := tx.QueryRow(ctx, "SELECT coalesce(current_schema(), '')").Scan(&schema); err != nil {
			return err
		}
		if schema == "" {
			return errors.New("pgpb: connString search_path has no accessible schema")
		}
		// BootstrapFunctions and BootstrapFunctionsTx use the database lock,
		// while WithSchema installs the shims under a schema-specific lock.
		for _, id := range []int64{bootstrapLockID, bootstrapLockID ^ hashJobID(schema)} {
			if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", id); err != nil {
				return err
			}
		}

		var role uint32
		err := tx.QueryRow(ctx, "SELECT oid FROM pg_roles WHERE rolname = $1", owner).Scan(&role)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("pgpb: owner role %q does not exist", owner)
		}
		if err != nil {
			return err
		}
		return transferShims(ctx, tx, schema, owner, role)
	})
}

func transferShims(ctx context.Context, tx pgx.Tx, schema, owner string, role uint32) error {
	// randomblob's definition depends on the pgcrypto namespace. Its
	// signature is fixed even in a database without the extension.
	functions := []string{randomBlobSignature}
	var operators []string
	for _, item := range functionShims {
		if item.functionSignature != "" {
			functions = append(functions, item.functionSignature)
		}
		if item.operatorSignature != "" {
			operators = append(operators, item.operatorSignature)
		}
	}

	// Resolve exact overloads in this schema only. The signatures used for
	// ALTER come from the bootstrap definitions, never from catalog text.
	prefix := quoteIdent(schema) + "."
	err := tx.QueryRow(ctx, `
		SELECT ARRAY(
			SELECT sig FROM unnest($1::text[]) AS s(sig)
			JOIN pg_proc p ON p.oid = to_regprocedure($3 || sig)
			JOIN pg_namespace n ON n.oid = p.pronamespace
			WHERE n.nspname = current_schema() AND p.prokind = 'f' AND p.proowner <> $4
		), ARRAY(
			SELECT sig FROM unnest($2::text[]) AS s(sig)
			JOIN pg_operator o ON o.oid = to_regoperator($3 || sig)
			JOIN pg_namespace n ON n.oid = o.oprnamespace
			WHERE n.nspname = current_schema() AND o.oprowner <> $4
		)`, functions, operators, prefix, role).Scan(&functions, &operators)
	if err != nil {
		return fmt.Errorf("pgpb: look up shim owners: %w", err)
	}
	for _, sig := range functions {
		if _, err := tx.Exec(ctx, "ALTER FUNCTION "+prefix+sig+" OWNER TO "+quoteIdent(owner)); err != nil {
			return fmt.Errorf("pgpb: transfer function %s: %w", sig, err)
		}
	}
	for _, sig := range operators {
		if _, err := tx.Exec(ctx, "ALTER OPERATOR "+prefix+sig+" OWNER TO "+quoteIdent(owner)); err != nil {
			return fmt.Errorf("pgpb: transfer operator %s: %w", sig, err)
		}
	}
	return nil
}
