package pgpb

import (
	"sync"
	"testing"
)

// TestBridge_ConcurrentSchemaSetup starts the bridge's schema setup from
// several instances at once, as happens when replicas start together.
// Without the advisory lock CREATE TABLE IF NOT EXISTS races and one
// instance fails to start.
func TestBridge_ConcurrentSchemaSetup(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	dbName := "pgpb_test_bridge_race_" + randomSuffix()
	db := openTestDB(t, pgURL, dbName)
	defer func() {
		db.Close()
		dropTestDB(t, pgURL, dbName)
	}()

	for _, stmt := range []string{
		`CREATE TABLE "_collections" ("id" TEXT PRIMARY KEY)`,
		`CREATE TABLE "_params" ("id" TEXT PRIMARY KEY, "value" JSONB)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("fixture: %v", err)
		}
	}

	const instances = 8
	var wg sync.WaitGroup
	errs := make(chan error, instances*2)
	start := make(chan struct{})
	for i := 0; i < instances; i++ {
		bridgeDB := openTestDB(t, pgURL, dbName)
		defer bridgeDB.Close()
		wg.Add(1)
		go func() {
			defer wg.Done()
			b := &RealtimeBridge{channelID: genChannelID(), db: bridgeDB}
			<-start
			errs <- b.createTables()
			errs <- b.createCacheInvalidationTriggers()
		}()
	}
	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent schema setup failed: %v", err)
		}
	}
}
