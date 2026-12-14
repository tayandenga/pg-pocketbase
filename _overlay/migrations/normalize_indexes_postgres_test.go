//go:build postgres

package migrations

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/dbutils"
)

func TestPostgresNormalizationIndexesRespectSchemaAndConstraints(t *testing.T) {
	dsn := disposableTestDatabase(t)
	db, err := core.DefaultDBConnect(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.DB().SetMaxOpenConns(1)
	schema := fmt.Sprintf("normalize_%d", time.Now().UnixNano())
	other := schema + "_other"
	exec := func(sql string) {
		t.Helper()
		if _, err := db.NewQuery(sql).Execute(); err != nil {
			t.Fatal(err)
		}
	}
	for _, namespace := range []string{schema, other} {
		exec("CREATE SCHEMA " + namespace)
		defer db.NewQuery("DROP SCHEMA " + namespace + " CASCADE").Execute()
		exec("CREATE TABLE " + namespace + ".source (id text PRIMARY KEY, value text UNIQUE, payload jsonb)")
		exec("CREATE INDEX external_index ON " + namespace + ".source (value)")
	}
	exec("SET search_path TO " + schema)
	indexes, err := normalizationIndexes(db, "source")
	if err != nil || len(indexes) != 1 || indexes[0].Name != "external_index" {
		t.Fatalf("schema/constraint filtering failed: indexes=%v err=%v", indexes, err)
	}
	parsed := dbutils.ParseIndex(indexes[0].SQL)
	if !parsed.IsValid() || parsed.TableName != schema+".source" {
		t.Fatalf("index definition lost its identity: %+v", parsed)
	}
	exec("CREATE INDEX json_lookup ON source USING gin (payload)")
	if _, err := normalizationIndexes(db, "source"); err == nil || !strings.Contains(err.Error(), "non-btree") {
		t.Fatalf("unsupported index method must fail before mutation: %v", err)
	}
	var retained int
	if err := db.NewQuery("SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'json_lookup'").Row(&retained); err != nil || retained != 1 {
		t.Fatalf("unsupported index was changed: retained=%d err=%v", retained, err)
	}
	exec("DROP INDEX json_lookup")
	for _, definition := range []string{
		"CREATE INDEX unsupported ON source (value) INCLUDE (payload)",
		"CREATE UNIQUE INDEX unsupported ON source (value) NULLS NOT DISTINCT",
		"CREATE INDEX unsupported ON source (value text_pattern_ops)",
		`CREATE INDEX unsupported ON source (value COLLATE "C")`,
		"CREATE INDEX unsupported ON source (value NULLS FIRST)",
		"CREATE INDEX unsupported ON source (lower(value))",
		"CREATE INDEX unsupported ON source (value) WITH (fillfactor=70)",
	} {
		t.Run(definition, func(t *testing.T) {
			exec(definition)
			if _, err := normalizationIndexes(db, "source"); err == nil || !strings.Contains(err.Error(), "unsupported PostgreSQL index") {
				t.Fatalf("nonportable btree must fail before mutation: %v", err)
			}
			if err := db.NewQuery("SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'unsupported'").Row(&retained); err != nil || retained != 1 {
				t.Fatalf("nonportable btree was changed: retained=%d err=%v", retained, err)
			}
			exec("DROP INDEX unsupported")
		})
	}
	exec("CREATE INDEX external_partial ON source (value) WHERE value <> ''")
	exec(`CREATE INDEX "External_Partial" ON source (value)`)
	indexes, err = normalizationIndexes(db, "source")
	if err != nil {
		t.Fatal(err)
	}
	for _, index := range indexes {
		if index.Name == "external_partial" {
			if normalizationIndexMatches("External_Partial", index.Name) {
				t.Fatal("case-distinct modeled index must not bypass external partial rejection")
			}
			if _, err := normalizationIndexSQL(index); err == nil {
				t.Fatal("unmodeled partial index must fail before mutation")
			}
		}
		if index.Name == "External_Partial" && !normalizationIndexMatches("External_Partial", index.Name) {
			t.Fatal("exact modeled index identity must match")
		}
	}
}

// disposableTestDatabase creates a fresh database on the PG_TEST_URL server
// and drops it when the test ends, so the test does not depend on a database
// named after the connecting user.
func disposableTestDatabase(t *testing.T) string {
	t.Helper()
	base := os.Getenv("PG_TEST_URL")
	if base == "" {
		t.Fatal("PG_TEST_URL must name a dedicated disposable PostgreSQL server")
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/postgres"
	admin, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	name := fmt.Sprintf("pgpb_migrations_%d", time.Now().UnixNano())
	if _, err := admin.Exec(`CREATE DATABASE "` + name + `"`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		admin.Exec(`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, name)
		if _, err := admin.Exec(`DROP DATABASE IF EXISTS "` + name + `"`); err != nil {
			t.Logf("drop %s: %v", name, err)
		}
	})
	u.Path = "/" + name
	return u.String()
}
