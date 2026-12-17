package pgpb

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/logger"
	"github.com/pocketbase/pocketbase/tools/types"
)

func newLogTestApp(t *testing.T) *pocketbase.PocketBase {
	t.Helper()
	data, aux := "pgpb_logs_"+randomSuffix(), "pgpb_logs_aux_"+randomSuffix()
	u := restrictedDatabases(t, data, aux)
	app := NewWithPostgres(u.String(), WithDataDBName(data), WithAuxDBName(aux),
		WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir()}))
	t.Cleanup(func() { shutdownTestApp(app) })
	if err := app.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	return app
}

// Flush synchronously through PocketBase's real batch writer. Restore
// the standard logger before reading the captured output.
func flushTestLogs(t *testing.T, app core.App) string {
	t.Helper()
	var output bytes.Buffer
	func() {
		defer log.SetOutput(log.Writer())
		log.SetOutput(&output)
		ctx := context.WithValue(context.Background(), logger.BlockKey, true)
		if err := app.Logger().Handler().(*logger.BatchHandler).WriteAll(ctx); err != nil {
			t.Fatal(err)
		}
	}()
	return output.String()
}

func TestPostgresLogBatchNUL(t *testing.T) {
	app := newLogTestApp(t)
	for i := range 20 {
		switch i {
		case 1:
			app.Logger().Info("h\x00ealth", "seq", i, "url", "/api/health?x=\x00",
				"nested", []any{map[string]any{"k\x00ey": []string{"a\x00b", "c\x00"}}},
				"raw", types.JSONRaw(`{"value":"d\u0000e"}`),
				"array", json.RawMessage(`["f\u0000g",9007199254740993]`),
				"literal", `\u0000`, "slash", "\\\x00")
		case 2:
			app.Logger().Info("request", "seq", i, "url", "/status?t=secret-token-xyz")
		default:
			app.Logger().Info("request", "seq", i)
		}
	}
	output := flushTestLogs(t, app)
	if strings.Contains(output, "secret-token-xyz") || strings.Contains(output, "Failed to write log") {
		t.Error("unexpected log write failure or leaked query token")
	}

	var count int
	err := app.AuxDB().NewQuery(`SELECT count(DISTINCT data->>'seq') FROM "_logs"`).Row(&count)
	if err != nil || count != 20 {
		t.Fatalf("stored %d of 20 log rows: %v", count, err)
	}
	var clean bool
	err = app.AuxDB().NewQuery(`SELECT message = 'health' AND data = '{
		"seq":1, "url":"/api/health?x=", "nested":[{"key":["ab","c"]}],
		"raw":{"value":"de"}, "array":["fg",9007199254740993],
		"literal":"\\u0000", "slash":"\\"
	}'::jsonb FROM "_logs" WHERE data->>'seq' = '1'`).Row(&clean)
	if err != nil || !clean {
		t.Fatalf("sanitized message and data did not match: %v", err)
	}
}

func TestPostgresLogBatchNULKeyCollisions(t *testing.T) {
	for _, typ := range []string{"json", "jsonb"} {
		t.Run(typ, func(t *testing.T) {
			app := newLogTestApp(t)
			if typ == "json" {
				if _, err := app.AuxDB().NewQuery(`ALTER TABLE "_logs" ALTER data TYPE json`).Execute(); err != nil {
					t.Fatal(err)
				}
			}
			app.Logger().Info("before")
			// PocketBase serializes map keys in sorted order. The raw nested
			// object puts the NUL-containing key last instead.
			app.Logger().Info("collision", "k\x00ey", "first", "key", "last",
				"nested", types.JSONRaw(`[{"key":"first","k\u0000ey":"last"}]`),
				"number", int64(9007199254740993))
			app.Logger().Info("after")
			flushTestLogs(t, app)

			var id, number string
			err := app.AuxDB().NewQuery(`SELECT id, data->>'number' FROM "_logs" WHERE message = 'collision'`).Row(&id, &number)
			if err != nil || number != "9007199254740993" {
				t.Fatalf("stored number = %q: %v", number, err)
			}
			entry, err := app.FindLogById(id)
			if err != nil {
				t.Errorf("FindLogById: %v", err)
			} else if entry.Data["key"] != "last" || !reflect.DeepEqual(entry.Data["nested"], []any{map[string]any{"key": "last"}}) {
				t.Errorf("expected last key to win: %v", entry.Data)
			}
			var logs []*core.Log
			if err := app.LogQuery().All(&logs); err != nil || len(logs) != 3 {
				t.Fatalf("LogQuery returned %d logs, want 3: %v", len(logs), err)
			}
		})
	}
}

func TestPostgresLogBatchIsolationAndSafeErrors(t *testing.T) {
	app := newLogTestApp(t)
	// Even the database error can contain the message and request URL.
	_, err := app.AuxDB().NewQuery(`
		CREATE FUNCTION reject_log() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.data->>'seq' = '2' THEN
				RAISE EXCEPTION 'rejected % %', NEW.message, NEW.data;
			END IF;
			RETURN NEW;
		END $$;
		CREATE TRIGGER reject_log BEFORE INSERT ON "_logs"
			FOR EACH ROW EXECUTE FUNCTION reject_log()`).Execute()
	if err != nil {
		t.Fatal(err)
	}

	for i := range 6 {
		if i == 2 {
			app.Logger().Error("private-message", "seq", i, "url", "/status?t=secret-token-xyz")
		} else {
			app.Logger().Info(fmt.Sprintf("row %d", i), "seq", i)
		}
	}
	output := flushTestLogs(t, app)
	if strings.Count(output, "Failed to write log") != 1 {
		t.Error("expected one log write failure")
	}
	for _, sensitive := range []string{"private-message", "/status", "secret-token-xyz"} {
		if strings.Contains(output, sensitive) {
			t.Error("failed row leaked request data")
		}
	}
	var seq []int
	err = app.AuxDB().NewQuery(`SELECT (data->>'seq')::int FROM "_logs" WHERE data ? 'seq' ORDER BY 1`).Column(&seq)
	if err != nil || !slices.Equal(seq, []int{0, 1, 3, 4, 5}) {
		t.Fatalf("committed sequences = %v, want rows before and after the rejection: %v", seq, err)
	}
}

func TestPostgresLogTruncation(t *testing.T) {
	app := newLogTestApp(t)
	prefix := strings.Repeat("a", 7999)
	app.Logger().Info(prefix+"é", "number", int64(9007199254740993), "oversized", strings.Repeat("z", 1<<17))
	app.Logger().Info("bad\xffencoding")
	app.Logger().Info(strings.Repeat("a", 7996) + "🙂x")
	flushTestLogs(t, app)
	var ok bool
	err := app.AuxDB().NewQuery(`SELECT count(*)=3 AND
		bool_or(message=repeat('a',7999) AND data->>'number'='9007199254740993'
			AND data->>'__pb_truncated__'='true' AND NOT data ? 'oversized') AND
		bool_or(message='bad�encoding') AND
		bool_or(message=repeat('a',7996)||'🙂')
		FROM _logs`).Row(&ok)
	if err != nil || !ok {
		t.Fatalf("log truncation mismatch: %v", err)
	}
}

func TestPostgresLongLogMessages(t *testing.T) {
	// Repeated characters compress well enough to fit in a B-tree entry.
	rng := rand.New(rand.NewPCG(1234, 5678))
	buf := make([]byte, 7999)
	for i := range buf {
		buf[i] = '!' + byte(rng.IntN(90))
	}
	prefix := string(buf)
	for _, mode := range []string{"fresh", "upgrade"} {
		t.Run(mode, func(t *testing.T) {
			app := newLogTestApp(t)
			if mode == "upgrade" {
				// The tenant migration is already recorded in the data database.
				if _, err := app.AuxDB().NewQuery(`
					DROP INDEX idx_logs_message;
					CREATE INDEX idx_logs_message ON _logs (message);
				`).Execute(); err != nil {
					t.Fatal(err)
				}
				if err := app.RunSystemMigrations(); err != nil {
					t.Fatal(err)
				}
			}
			indexID := func() int64 {
				t.Helper()
				var id int64
				if err := app.AuxDB().NewQuery(`SELECT c.oid::bigint FROM pg_class c JOIN pg_am am ON am.oid = c.relam
					WHERE c.oid = 'idx_logs_message'::regclass AND am.amname = 'hash'`).Row(&id); err != nil {
					t.Fatal(err)
				}
				return id
			}
			before := indexID()
			if err := app.RunSystemMigrations(); err != nil {
				t.Fatal(err)
			}
			if indexID() != before {
				t.Fatal("replaced an existing hash index")
			}

			entry := &core.Log{Message: prefix + "é"}
			entry.Id = "direct"
			if err := app.AuxSave(entry); err != nil {
				t.Fatal(err)
			}
			app.Logger().Info(prefix + "é")
			flushTestLogs(t, app)
			var messages []string
			if err := app.AuxDB().NewQuery("SELECT message FROM _logs").Column(&messages); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(messages, []string{prefix, prefix}) {
				t.Fatalf("expected two complete ASCII prefixes, got %d rows", len(messages))
			}
		})
	}

	t.Run("preserve_custom_btree", func(t *testing.T) {
		app := newLogTestApp(t)
		cases := []struct {
			name string
			ddl  string
		}{
			{"text_pattern_ops", "CREATE INDEX idx_logs_message ON _logs (message text_pattern_ops)"},
			{"sort_order", "CREATE INDEX idx_logs_message ON _logs (message DESC)"},
			{"collation", `CREATE INDEX idx_logs_message ON _logs (message COLLATE "POSIX")`},
			{"fillfactor", "CREATE INDEX idx_logs_message ON _logs (message) WITH (fillfactor = 80)"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := app.AuxDB().NewQuery("DROP INDEX IF EXISTS idx_logs_message; " + tc.ddl).Execute(); err != nil {
					t.Fatal(err)
				}
				readIndex := func() (int64, string) {
					t.Helper()
					var row struct {
						OID int64  `db:"oid"`
						Def string `db:"def"`
					}
					if err := app.AuxDB().NewQuery(`SELECT c.oid::bigint AS oid, pg_get_indexdef(c.oid) AS def
						FROM pg_class c WHERE c.oid = 'idx_logs_message'::regclass`).One(&row); err != nil {
						t.Fatal(err)
					}
					return row.OID, row.Def
				}
				beforeOID, beforeDef := readIndex()
				if err := app.RunSystemMigrations(); err != nil {
					t.Fatal(err)
				}
				afterOID, afterDef := readIndex()
				if afterOID != beforeOID || afterDef != beforeDef {
					t.Fatalf("custom index replaced: before=(%d, %q) after=(%d, %q)", beforeOID, beforeDef, afterOID, afterDef)
				}
			})
		}
	})
}
