package pgpb

import (
	"database/sql"
	"fmt"
	"net/url"
)

// functionShims are the objects that provide SQLite-equivalent functions in
// PostgreSQL. They must exist before any PocketBase migration runs. Each is
// created only when missing or different (see ensureSchema).
var functionShims = []schemaItem{
	// pgcrypto extension for gen_random_bytes
	{
		name:    "extension pgcrypto",
		present: exists(`SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pgcrypto')`),
		apply:   execAll(`CREATE EXTENSION IF NOT EXISTS "pgcrypto"`),
	},

	// Equality operator + hash operator class for json type.
	// PostgreSQL has no native json = json operator, which breaks SELECT DISTINCT
	// on any table with JSON columns (PocketBase's json field type).
	// DISTINCT requires both an equality operator and a hash function.
	functionItem("pgpb_json_eq(json, json)", `CREATE OR REPLACE FUNCTION pgpb_json_eq(a json, b json) RETURNS boolean AS $fn$
	SELECT a::text = b::text
	$fn$ LANGUAGE SQL IMMUTABLE STRICT`),

	{
		name:    "operator =(json, json)",
		present: exists(`SELECT to_regoperator('=(json,json)') IS NOT NULL`),
		apply: execAll(`DO $$ BEGIN
		CREATE OPERATOR = (
			LEFTARG = json,
			RIGHTARG = json,
			FUNCTION = pgpb_json_eq,
			COMMUTATOR = =
		);
	EXCEPTION WHEN duplicate_function THEN NULL;
	END $$`),
	},

	functionItem("pgpb_json_hash(json)", `CREATE OR REPLACE FUNCTION pgpb_json_hash(j json) RETURNS integer AS $fn$
	SELECT hashtext(j::text)
	$fn$ LANGUAGE SQL IMMUTABLE STRICT`),

	{
		name:    "operator class pgpb_json_ops",
		present: exists(`SELECT EXISTS (SELECT 1 FROM pg_opclass WHERE opcname = 'pgpb_json_ops')`),
		apply: execAll(`DO $$ BEGIN
		CREATE OPERATOR CLASS pgpb_json_ops DEFAULT FOR TYPE json USING hash AS
			OPERATOR 1 = (json, json),
			FUNCTION 1 pgpb_json_hash(json);
	EXCEPTION WHEN duplicate_object THEN NULL;
	END $$`),
	},

	// Equality operator for (text, json) — PocketBase stores some relation fields
	// as JSON type. When PB generates JOINs like "roles.id = users.role",
	// PostgreSQL has no = operator for (text, json). This operator extracts the
	// JSON scalar as unquoted text for comparison.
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

	{
		name:    "operator =(text, json)",
		present: exists(`SELECT to_regoperator('=(text,json)') IS NOT NULL`),
		apply: execAll(`DO $$ BEGIN
		CREATE OPERATOR = (
			LEFTARG = text,
			RIGHTARG = json,
			FUNCTION = pgpb_text_eq_json,
			COMMUTATOR = =
		);
	EXCEPTION WHEN duplicate_function THEN NULL;
	END $$`),
	},

	{
		name:    "operator =(json, text)",
		present: exists(`SELECT to_regoperator('=(json,text)') IS NOT NULL`),
		apply: execAll(`DO $$ BEGIN
		CREATE OPERATOR = (
			LEFTARG = json,
			RIGHTARG = text,
			FUNCTION = pgpb_json_eq_text,
			COMMUTATOR = =
		);
	EXCEPTION WHEN duplicate_function THEN NULL;
	END $$`),
	},

	// Case-insensitive collation (SQLite NOCASE equivalent)
	{
		name:    "collation nocase",
		present: exists(`SELECT EXISTS (SELECT 1 FROM pg_collation WHERE collname = 'nocase')`),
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

	// randomblob(integer) -> bytea (SQLite built-in)
	functionItem("randomblob(integer)", `CREATE OR REPLACE FUNCTION randomblob(length integer)
	RETURNS bytea
	LANGUAGE SQL
	VOLATILE
	AS $fn$
		SELECT gen_random_bytes(length)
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

	// json_extract(jsonb, text) -> text (SQLite JSON_EXTRACT compatibility)
	// PocketBase's SimpleFieldResolver hardcodes JSON_EXTRACT() for data.* filters
	// (e.g., log queries with data.status = 200). This shim translates to PostgreSQL's
	// jsonb path extraction, returning text to match SQLite's behavior.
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

	// json_extract(json, text) -> jsonb (overload for JSON-typed columns like _logs.data)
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

// BootstrapFunctions creates all PostgreSQL function shims required by PocketBase.
// This must be called on each database before running migrations.
// If the database does not exist, it will be auto-created.
func BootstrapFunctions(connString string, dbName string) error {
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

	// Missing or changed objects are created in one transaction under an
	// advisory lock: instances starting together otherwise race on CREATE OR
	// REPLACE FUNCTION ("tuple concurrently updated"). An unchanged database
	// sees no DDL.
	if err := ensureSchema(db, bootstrapLockID, functionShims); err != nil {
		return fmt.Errorf("pgpb: failed to execute function shims: %w", err)
	}

	return nil
}

// bootstrapLockID serializes BootstrapFunctions across instances.
var bootstrapLockID = hashJobID("pgpb_bootstrap_functions")
