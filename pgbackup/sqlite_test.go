//go:build !postgres && !no_default_driver

package pgbackup

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
)

func TestSQLiteBackup(t *testing.T) {
	dir := os.Getenv("BACKUP_TEST_DIR")
	if dir == "" {
		dir = t.TempDir()
	}
	app := pocketbase.NewWithConfig(pocketbase.Config{DefaultDataDir: dir, DefaultEncryptionEnv: encryptionEnv})
	defer stopApp(app)
	check(t, app.Bootstrap())
	if want := os.Getenv("BACKUP_TEST_DIGEST"); want != "" {
		if got := verify(t, app, false, os.Getenv("BACKUP_TEST_LOGS") == "true"); got != want {
			t.Fatal("restored SQLite values changed")
		}
		return
	}
	if field := os.Getenv("BACKUP_TEST_LONG_FIELD"); field != "" {
		col := core.NewBaseCollection("wide")
		col.Fields.Add(&core.TextField{Name: field})
		check(t, app.Save(col))
		r := core.NewRecord(col)
		r.Set(field, "retained")
		check(t, app.Save(r))
		check(t, app.CreateBackup(t.Context(), "native.zip"))
		return
	}
	seed(t, app, false)
	sum := verify(t, app, false, true)
	// Exercise legacy SQLite content that PostgreSQL text and jsonb cannot store.
	_, err := app.AuxDB().NewQuery(`UPDATE _logs SET message='rea'||char(0)||'dy',data='{"attr":"o\u0000k","literal":"\\u0000"}' WHERE id='log123456789012'`).Execute()
	check(t, err)
	check(t, app.CreateBackup(t.Context(), "native.zip"))
	check(t, os.WriteFile(filepath.Join(dir, "digest"), []byte(sum), 0600))
}
