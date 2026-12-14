package pgpb

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
)

// readSettingsLikeRequests reads the settings fields request handling reads
// without any lock (rate limits in apis.skipRateLimit and the rate limiter,
// trusted proxy headers in RealIP, meta, SMTP) until stop is closed.
func readSettingsLikeRequests(app core.App, stop <-chan struct{}, reads *atomic.Int64) {
	var sink int
	for {
		select {
		case <-stop:
			return
		default:
		}
		s := app.Settings()
		if s.RateLimits.Enabled {
			sink++
		}
		for _, rule := range s.RateLimits.Rules {
			sink += len(rule.Label) + rule.MaxRequests
		}
		sink += len(s.Meta.AppName) + len(s.Meta.AppURL) + len(s.Meta.SenderAddress)
		for _, h := range s.TrustedProxy.Headers {
			sink += len(h)
		}
		sink += len(s.SMTP.Host) + s.SMTP.Port
		reads.Add(1)
	}
}

// settingsVariant returns settings whose slices and strings differ in size
// from one save to the next, so a torn read is a real possibility.
func settingsVariant(app core.App, i int) (*core.Settings, string) {
	s := &core.Settings{}
	if err := s.Merge(app.Settings()); err != nil {
		panic(err)
	}
	name := "race-" + strings.Repeat("x", i%7) + "-" + randomSuffix()
	s.Meta.AppName = name
	s.RateLimits.Enabled = i%2 == 0
	s.RateLimits.Rules = nil
	for j := 0; j <= i%5; j++ {
		s.RateLimits.Rules = append(s.RateLimits.Rules, core.RateLimitRule{
			Label:       "/api/race" + strings.Repeat("y", j),
			MaxRequests: 10 + j,
			Duration:    3,
		})
	}
	s.TrustedProxy.Headers = []string{"X-Forwarded-For", strings.Repeat("X-Real-IP", 1+i%3)}
	s.SMTP.Host = "smtp" + strings.Repeat(".example", 1+i%4) + ".com"
	s.SMTP.Port = 25 + i
	return s, name
}

func startRaceApp(t *testing.T, pgURL, dataDB, auxDB, appName string) *pocketbase.PocketBase {
	t.Helper()
	app := NewWithPostgres(withQueryParam(t, pgURL, "application_name", appName),
		WithDataDBName(dataDB), WithAuxDBName(auxDB), WithBridge(),
		withListenTiming(200*time.Millisecond, 0),
		WithPocketBaseConfig(pocketbase.Config{DefaultDataDir: t.TempDir()}))
	if err := app.Bootstrap(); err != nil {
		t.Fatalf("bootstrap %s: %v", appName, err)
	}
	serveTestApp(t, app)
	return app
}

// waitForAppName waits until app has loaded the given app name. It reads
// the name the way a request does.
func waitForAppName(t *testing.T, app core.App, want string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for app.Settings().Meta.AppName != want {
		if time.Now().After(deadline) {
			t.Fatalf("app name %q, want %q", app.Settings().Meta.AppName, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestSettingsReload_ReadersDoNotRaceTheBridge: b's request-like readers run
// while a saves the settings again and again. Every save reaches b through
// the bridge's trigger NOTIFY, and b reloads from the listener goroutine.
// A reload that decodes into the settings b's readers hold is a data race.
func TestSettingsReload_ReadersDoNotRaceTheBridge(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	suffix := randomSuffix()
	dataDB, auxDB := "pgpb_reloadrace_"+suffix, "pgpb_reloadrace_aux_"+suffix
	defer func() {
		dropTestDB(t, pgURL, dataDB)
		dropTestDB(t, pgURL, auxDB)
	}()

	a := startRaceApp(t, pgURL, dataDB, auxDB, "pgpb_reloadrace_a_"+suffix)
	defer shutdownTestApp(a)
	b := startRaceApp(t, pgURL, dataDB, auxDB, "pgpb_reloadrace_b_"+suffix)
	defer shutdownTestApp(b)

	stop := make(chan struct{})
	var reads atomic.Int64
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { readSettingsLikeRequests(b, stop, &reads) })
	}

	var last string
	for i := range 25 {
		s, name := settingsVariant(a, i)
		if err := a.Save(s); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("save %d: %v", i, err)
		}
		last = name
		time.Sleep(10 * time.Millisecond)
	}
	waitForAppName(t, b, last)
	close(stop)
	wg.Wait()

	if reads.Load() == 0 {
		t.Fatal("the readers never ran")
	}
	if got := len(b.Settings().RateLimits.Rules); got != 24%5+1 {
		t.Fatalf("b has %d rate limit rules, want %d", got, 24%5+1)
	}
}

// TestSettingsReload_ReadersDoNotRaceTheRelistenReload: the reload that
// runs after a LISTEN connection comes back must not race the readers
// either.
func TestSettingsReload_ReadersDoNotRaceTheRelistenReload(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	suffix := randomSuffix()
	dataDB, auxDB := "pgpb_relistenrace_"+suffix, "pgpb_relistenrace_aux_"+suffix
	defer func() {
		dropTestDB(t, pgURL, dataDB)
		dropTestDB(t, pgURL, auxDB)
	}()

	a := startRaceApp(t, pgURL, dataDB, auxDB, "pgpb_relistenrace_a_"+suffix)
	defer shutdownTestApp(a)
	bName := "pgpb_relistenrace_b_" + suffix
	b := startRaceApp(t, pgURL, dataDB, auxDB, bName)
	defer shutdownTestApp(b)

	stop := make(chan struct{})
	var reads atomic.Int64
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { readSettingsLikeRequests(b, stop, &reads) })
	}

	admin := adminDB(t, pgURL)
	var last string
	for i := range 5 {
		var killed int
		if err := admin.QueryRow(`
			SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity
			WHERE application_name = $1 AND query LIKE 'LISTEN %'`, bName).Scan(&killed); err != nil {
			t.Fatal(err)
		}
		// written while b does not listen: only the reload after the
		// reconnect brings it over
		s, name := settingsVariant(a, i)
		if err := a.Save(s); err != nil {
			t.Fatalf("save %d: %v", i, err)
		}
		last = name
		waitForAppName(t, b, last)
	}
	close(stop)
	wg.Wait()

	if reads.Load() == 0 {
		t.Fatal("the readers never ran")
	}
}

// TestSettingsReload_UpstreamSaveIdiom: the upstream idiom changes the live
// settings and saves them. Since a reload installs a new copy, the saved
// value must still end up live on this instance and on the other one, and
// an OnSettingsReload hook must see it after e.Next().
func TestSettingsReload_UpstreamSaveIdiom(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	suffix := randomSuffix()
	dataDB, auxDB := "pgpb_saveidiom_"+suffix, "pgpb_saveidiom_aux_"+suffix
	defer func() {
		dropTestDB(t, pgURL, dataDB)
		dropTestDB(t, pgURL, auxDB)
	}()

	a := startRaceApp(t, pgURL, dataDB, auxDB, "pgpb_saveidiom_a_"+suffix)
	defer shutdownTestApp(a)
	b := startRaceApp(t, pgURL, dataDB, auxDB, "pgpb_saveidiom_b_"+suffix)
	defer shutdownTestApp(b)

	var seenInHook atomic.Value
	seenInHook.Store("")
	a.OnSettingsReload().BindFunc(func(e *core.SettingsReloadEvent) error {
		if err := e.Next(); err != nil {
			return err
		}
		seenInHook.Store(e.App.Settings().Meta.AppName)
		return nil
	})

	want := "idiom-" + suffix
	s := a.Settings()
	before := s
	s.Meta.AppName = want
	if err := a.Save(s); err != nil {
		t.Fatalf("save: %v", err)
	}

	if got := a.Settings().Meta.AppName; got != want {
		t.Fatalf("a: app name %q, want %q", got, want)
	}
	if a.Settings() == before {
		t.Fatal("the reload after the save did not install new settings")
	}
	if got := seenInHook.Load().(string); got != want {
		t.Fatalf("OnSettingsReload saw %q after e.Next(), want %q", got, want)
	}
	waitForAppName(t, b, want)

	// a transaction's copy of the app reads the same current settings
	err := a.RunInTransaction(func(txApp core.App) error {
		if got := txApp.Settings().Meta.AppName; got != want {
			t.Errorf("transaction app: app name %q, want %q", got, want)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
