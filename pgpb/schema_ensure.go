package pgpb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// schemaItem is one database object the overlay needs. present answers
// whether the object exists in the wanted shape; apply creates or replaces it.
// Neither runs DDL unless the object is missing or different, so an
// unchanged database sees no DDL (and takes no DDL lock) at start.
type schemaItem struct {
	name    string
	present func(ctx context.Context, q querier) (bool, error)
	apply   func(ctx context.Context, tx *sql.Tx) error

	// Only functions and operators installed by bootstrap are transferable.
	functionSignature string
	operatorSignature string
}

type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// ensureSchema checks every item without a lock; only when one is missing
// or different does it take the advisory lock, check again and apply what is
// still missing, all in one transaction.
func ensureSchema(db *sql.DB, lockID int64, items []schemaItem) error {
	ctx := context.Background()

	missing, err := missingItems(ctx, db, items)
	if err != nil || len(missing) == 0 {
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := ensureSchemaTx(ctx, tx, lockID, missing); err != nil {
		return err
	}
	return tx.Commit()
}

func ensureSchemaTx(ctx context.Context, tx *sql.Tx, lockID int64, items []schemaItem) error {
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", lockID); err != nil {
		return err
	}

	missing, err := missingItems(ctx, tx, items)
	if err != nil {
		return err
	}
	for _, item := range missing {
		if err := item.apply(ctx, tx); err != nil {
			return fmt.Errorf("%s: %w", item.name, err)
		}
	}

	return nil
}

func missingItems(ctx context.Context, q querier, items []schemaItem) ([]schemaItem, error) {
	var missing []schemaItem
	for _, item := range items {
		ok, err := item.present(ctx, q)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", item.name, err)
		}
		if !ok {
			missing = append(missing, item)
		}
	}
	return missing, nil
}

func exists(query string, args ...any) func(ctx context.Context, q querier) (bool, error) {
	return func(ctx context.Context, q querier) (bool, error) {
		var ok bool
		err := q.QueryRowContext(ctx, query, args...).Scan(&ok)
		return ok, err
	}
}

func execAll(stmts ...string) func(ctx context.Context, tx *sql.Tx) error {
	return func(ctx context.Context, tx *sql.Tx) error {
		for _, stmt := range stmts {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	}
}

// tableItem creates a table (and its extra statements, e.g. indexes) when
// the relation is missing.
func tableItem(table string, stmts ...string) schemaItem {
	return schemaItem{
		name:    "table " + table,
		present: exists(`SELECT to_regclass($1) IS NOT NULL`, quoteIdent(table)),
		apply:   execAll(stmts...),
	}
}

// indexItem creates an index when it is missing.
func indexItem(index string, stmt string) schemaItem {
	return schemaItem{
		name:    "index " + index,
		present: exists(`SELECT to_regclass($1) IS NOT NULL`, quoteIdent(index)),
		apply:   execAll(stmt),
	}
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// functionItem keeps a function in the wanted definition. The comment on the
// function carries a hash of the definition, so a changed definition is
// replaced and an unchanged one is left alone. A replacement that changes
// the return type needs a drop; that happens only when nothing depends on the
// function, otherwise the start fails naming the dependents.
func functionItem(signature, definition string) schemaItem {
	marker := definitionMarker(definition)
	return schemaItem{
		name:              "function " + signature,
		functionSignature: signature,
		present: exists(
			`SELECT coalesce(obj_description(to_regprocedure($1), 'pg_proc'), '') = $2`,
			signature, marker,
		),
		apply: func(ctx context.Context, tx *sql.Tx) error {
			if err := replaceFunction(ctx, tx, signature, definition); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, fmt.Sprintf(`COMMENT ON FUNCTION %s IS '%s'`, signature, marker))
			return err
		},
	}
}

func definitionMarker(definition string) string {
	sum := sha256.Sum256([]byte(definition))
	return "pgpb:" + hex.EncodeToString(sum[:])
}

func replaceFunction(ctx context.Context, tx *sql.Tx, signature, definition string) error {
	if _, err := tx.ExecContext(ctx, "SAVEPOINT pgpb_replace_function"); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, definition)
	if err == nil {
		_, err = tx.ExecContext(ctx, "RELEASE SAVEPOINT pgpb_replace_function")
		return err
	}

	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42P13" {
		return err
	}
	if _, rbErr := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT pgpb_replace_function"); rbErr != nil {
		return rbErr
	}

	if err := dropFunctionWithoutDependents(ctx, tx, signature); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, definition)
	return err
}

// absentFunctionItem removes a function left by an older overlay version.
func absentFunctionItem(signature string) schemaItem {
	return schemaItem{
		name:    "obsolete function " + signature,
		present: exists(`SELECT to_regprocedure($1) IS NULL`, signature),
		apply: func(ctx context.Context, tx *sql.Tx) error {
			return dropFunctionWithoutDependents(ctx, tx, signature)
		},
	}
}

// dropFunctionWithoutDependents drops a function only when no other object
// depends on it; otherwise it fails naming the dependent objects, so an
// index or a view built on a shim is never dropped by a start.
func dropFunctionWithoutDependents(ctx context.Context, tx *sql.Tx, signature string) error {
	var dependents sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT string_agg(DISTINCT CASE
				WHEN r.oid IS NOT NULL THEN pg_describe_object('pg_class'::regclass, r.ev_class, 0)
				ELSE pg_describe_object(d.classid, d.objid, d.objsubid)
			END, ', ')
		FROM pg_depend d
		LEFT JOIN pg_rewrite r ON d.classid = 'pg_rewrite'::regclass AND r.oid = d.objid
		WHERE d.refclassid = 'pg_proc'::regclass
			AND d.refobjid = to_regprocedure($1)
			AND d.deptype IN ('n', 'a')
	`, signature).Scan(&dependents)
	if err != nil {
		return err
	}
	if dependents.Valid && dependents.String != "" {
		return fmt.Errorf("pgpb: function %s must be dropped to change its definition, but %s depend(s) on it; drop or change the dependent objects first", signature, dependents.String)
	}

	_, err = tx.ExecContext(ctx, "DROP FUNCTION IF EXISTS "+signature)
	return err
}
