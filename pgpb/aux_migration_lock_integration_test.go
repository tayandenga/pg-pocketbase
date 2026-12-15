package pgpb

import (
	"sync"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
)

// slowAuxCommitSQL makes every commit of an auxiliary transaction that
// inserted into slow_commit wait half a second. The wait sits between the
// commit of the data transaction and the commit of the auxiliary one, where
// a lock held only by the data transaction is already released.
const slowAuxCommitSQL = `
	CREATE TABLE slow_commit (n INT NOT NULL);
	CREATE FUNCTION slow_commit_sleep() RETURNS trigger LANGUAGE plpgsql AS $f$
	BEGIN
		PERFORM pg_sleep(0.5);
		RETURN NULL;
	END $f$;
	CREATE CONSTRAINT TRIGGER slow_commit_t AFTER INSERT ON slow_commit
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION slow_commit_sleep();
`

// runTogether runs fn for every app at the same moment and returns the errors.
func runTogether(apps []*pocketbase.PocketBase, fn func(app *pocketbase.PocketBase) error) []error {
	errs := make([]error, len(apps))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, app := range apps {
		wg.Go(func() {
			<-start
			errs[i] = fn(app)
		})
	}
	close(start)
	wg.Wait()
	return errs
}

// TestBootstrap_TwoInstancesOnEmptyAuxDB starts two instances at once against
// an auxiliary database without _logs (finding L12-2). The auxiliary commit is
// slowed down, so an instance that is let in when the first one's data
// transaction commits sees 1640988000_aux_init recorded, cannot see the
// uncommitted _logs, reapplies the migration and fails with a duplicate key
// on pg_type. Both instances must start.
func TestBootstrap_TwoInstancesOnEmptyAuxDB(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	suffix := randomSuffix()
	dataDB, auxDB := "pgpb_auxlock_"+suffix, "pgpb_auxlock_aux_"+suffix
	defer func() {
		dropTestDB(t, pgURL, dataDB)
		dropTestDB(t, pgURL, auxDB)
	}()

	aux := openTestDB(t, pgURL, auxDB)
	defer aux.Close()
	if _, err := aux.Exec(slowAuxCommitSQL + `
		CREATE FUNCTION slow_commit_on_ddl() RETURNS event_trigger LANGUAGE plpgsql AS $f$
		BEGIN
			INSERT INTO slow_commit (n) VALUES (1);
		END $f$;
		CREATE EVENT TRIGGER slow_commit_ddl ON ddl_command_end
			WHEN TAG IN ('CREATE TABLE') EXECUTE FUNCTION slow_commit_on_ddl();
	`); err != nil {
		t.Fatalf("slow commit: %v", err)
	}

	apps := make([]*pocketbase.PocketBase, 2)
	for i := range apps {
		apps[i] = NewWithPostgres(pgURL, WithDataDBName(dataDB), WithAuxDBName(auxDB),
			WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir()}))
	}
	defer func() {
		for _, app := range apps {
			shutdownTestApp(app)
		}
	}()

	for i, err := range runTogether(apps, func(app *pocketbase.PocketBase) error { return app.Bootstrap() }) {
		if err != nil {
			t.Fatalf("instance %d: %v", i, err)
		}
	}

	var rows int
	if err := apps[0].DB().NewQuery(`SELECT COUNT(*) FROM _migrations WHERE file = '1640988000_aux_init.go'`).Row(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("1640988000_aux_init.go recorded %d times", rows)
	}
	var created int
	if err := aux.QueryRow(`SELECT COUNT(*) FROM slow_commit`).Scan(&created); err != nil {
		t.Fatal(err)
	}
	if created != 1 {
		t.Fatalf("_logs was created %d times", created)
	}
}

// auxProbeMigration has the shape of 1640988000_aux_init: it creates an
// auxiliary table and is reapplied when that table cannot be seen. Its
// auxiliary commit is slowed down by slowAuxCommitSQL.
func auxProbeMigration(file string) core.MigrationsList {
	var list core.MigrationsList
	list.Add(&core.Migration{
		File: file,
		Up: func(txApp core.App) error {
			if _, err := txApp.AuxDB().NewQuery(`CREATE TABLE IF NOT EXISTS probe_logs (id TEXT PRIMARY KEY)`).Execute(); err != nil {
				return err
			}
			_, err := txApp.AuxDB().NewQuery(`INSERT INTO slow_commit (n) VALUES (1)`).Execute()
			return err
		},
		Down: func(txApp core.App) error {
			_, err := txApp.AuxDB().NewQuery(`DROP TABLE probe_logs`).Execute()
			return err
		},
		ReapplyCondition: func(txApp core.App, runner *core.MigrationsRunner, fileName string) (bool, error) {
			return !txApp.AuxHasTable("probe_logs"), nil
		},
	})
	return list
}

// TestMigrationsUp_HoldsTheLockUntilTheAuxCommit runs the same auxiliary
// migration from several instances at once. It must run once, and every
// runner must succeed.
func TestMigrationsUp_HoldsTheLockUntilTheAuxCommit(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	suffix := randomSuffix()
	dataDB, auxDB := "pgpb_auxup_"+suffix, "pgpb_auxup_aux_"+suffix
	defer func() {
		dropTestDB(t, pgURL, dataDB)
		dropTestDB(t, pgURL, auxDB)
	}()

	const instances = 3
	apps := make([]*pocketbase.PocketBase, instances)
	for i := range apps {
		apps[i] = NewWithPostgres(pgURL, WithDataDBName(dataDB), WithAuxDBName(auxDB),
			WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir()}))
		if err := apps[i].Bootstrap(); err != nil {
			t.Fatalf("bootstrap %d: %v", i, err)
		}
	}
	defer func() {
		for _, app := range apps {
			shutdownTestApp(app)
		}
	}()
	if _, err := apps[0].AuxDB().NewQuery(slowAuxCommitSQL).Execute(); err != nil {
		t.Fatalf("slow commit: %v", err)
	}

	const file = "1800000000_aux_probe.go"
	list := auxProbeMigration(file)
	for i, err := range runTogether(apps, func(app *pocketbase.PocketBase) error {
		_, err := core.NewMigrationsRunner(app, list).Up()
		return err
	}) {
		if err != nil {
			t.Fatalf("instance %d: %v", i, err)
		}
	}

	var runs int
	if err := apps[0].AuxDB().NewQuery(`SELECT COUNT(*) FROM slow_commit`).Row(&runs); err != nil {
		t.Fatal(err)
	}
	if runs != 1 {
		t.Fatalf("the migration ran %d times", runs)
	}
}

// TestMigrations_SameDatabaseForBothPools points the data and auxiliary pools
// at one database. The migrations lock is then taken twice in that database by
// one runner, on two connections, and must not wait for itself.
func TestMigrations_SameDatabaseForBothPools(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	db := "pgpb_auxsame_" + randomSuffix()
	defer dropTestDB(t, pgURL, db)

	apps := make([]*pocketbase.PocketBase, 2)
	for i := range apps {
		apps[i] = NewWithPostgres(pgURL, WithDataDBName(db), WithAuxDBName(db),
			WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir()}))
	}
	defer func() {
		for _, app := range apps {
			shutdownTestApp(app)
		}
	}()

	const limit = 30 * time.Second
	within := func(name string, fn func() []error) {
		t.Helper()
		done := make(chan []error, 1)
		started := time.Now()
		go func() { done <- fn() }()
		select {
		case errs := <-done:
			for i, err := range errs {
				if err != nil {
					t.Fatalf("%s, instance %d: %v", name, i, err)
				}
			}
			t.Logf("%s took %s", name, time.Since(started).Round(time.Millisecond))
		case <-time.After(limit):
			t.Fatalf("%s did not finish in %s: the migrations lock waits for itself", name, limit)
		}
	}

	within("bootstrap", func() []error {
		return runTogether(apps, func(app *pocketbase.PocketBase) error { return app.Bootstrap() })
	})

	if _, err := apps[0].AuxDB().NewQuery(slowAuxCommitSQL).Execute(); err != nil {
		t.Fatalf("slow commit: %v", err)
	}
	const file = "1800000000_aux_probe.go"
	list := auxProbeMigration(file)
	within("up", func() []error {
		return runTogether(apps, func(app *pocketbase.PocketBase) error {
			_, err := core.NewMigrationsRunner(app, list).Up()
			return err
		})
	})
	within("down", func() []error {
		return runTogether(apps, func(app *pocketbase.PocketBase) error {
			_, err := core.NewMigrationsRunner(app, list).Down(1)
			return err
		})
	})

	var runs, recorded int
	if err := apps[0].DB().NewQuery(`SELECT COUNT(*) FROM slow_commit`).Row(&runs); err != nil {
		t.Fatal(err)
	}
	if runs != 1 {
		t.Fatalf("the migration ran %d times", runs)
	}
	if err := apps[0].DB().NewQuery(`SELECT COUNT(*) FROM _migrations WHERE file = {:f}`).Bind(map[string]any{"f": file}).Row(&recorded); err != nil {
		t.Fatal(err)
	}
	if recorded != 0 {
		t.Fatalf("the migration is still recorded after down (%d rows)", recorded)
	}
}
