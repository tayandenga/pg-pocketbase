package pgpb

import (
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase"
)

// TestS3AutoConfig_SavesACopy: the S3 settings from the environment are
// saved and become live, and the settings readers held before stay as
// they were (the hook changes a copy, not the live settings).
func TestS3AutoConfig_SavesACopy(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	suffix := randomSuffix()
	dataDB, auxDB := "pgpb_s3auto_"+suffix, "pgpb_s3auto_aux_"+suffix
	defer func() {
		dropTestDB(t, pgURL, dataDB)
		dropTestDB(t, pgURL, auxDB)
	}()

	t.Setenv("PB_S3_ENABLED", "true")
	t.Setenv("PB_S3_ENDPOINT", "http://s3.invalid:9000")
	t.Setenv("PB_S3_BUCKET", "bucket-"+suffix)
	t.Setenv("PB_S3_REGION", "us-east-1")
	t.Setenv("PB_S3_ACCESS_KEY", "key")
	t.Setenv("PB_S3_SECRET", "secret")

	app := NewWithPostgres(pgURL, WithDataDBName(dataDB), WithAuxDBName(auxDB),
		WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir()}))
	defer shutdownTestApp(app)
	BindS3AutoConfig(app)
	if err := app.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	held := app.Settings()
	serveTestApp(t, app)

	if got := app.Settings().S3.Bucket; got != "bucket-"+suffix {
		t.Fatalf("live S3 bucket %q", got)
	}
	if held.S3.Enabled {
		t.Fatal("the settings held before the hook were changed in place")
	}

	var stored string
	if err := app.DB().NewQuery(`SELECT value FROM _params WHERE id = 'settings'`).Row(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stored, "bucket-"+suffix) {
		t.Fatal("the S3 settings were not saved")
	}
}
