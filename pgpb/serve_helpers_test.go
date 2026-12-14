package pgpb

import (
	"context"
	"database/sql"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
)

// serveTestApp runs the OnServe hooks (bridge, temp KV, backup lock, ...)
// without opening an HTTP listener.
func serveTestApp(t *testing.T, app *pocketbase.PocketBase) {
	t.Helper()
	r, err := newTestRouter(app)
	if err != nil {
		t.Fatalf("router: %v", err)
	}
	if err := triggerServe(app, r); err != nil {
		t.Fatalf("serve hooks: %v", err)
	}
}

func newTestRouter(app *pocketbase.PocketBase) (*router.Router[*core.RequestEvent], error) {
	return apis.NewRouter(app)
}

func triggerServe(app *pocketbase.PocketBase, r *router.Router[*core.RequestEvent]) error {
	return app.OnServe().Trigger(&core.ServeEvent{App: app, Router: r})
}

// withQueryParam returns pgURL with one extra query parameter.
func withQueryParam(t *testing.T, pgURL, key, value string) string {
	t.Helper()
	u, err := url.Parse(pgURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set(key, value)
	u.RawQuery = q.Encode()
	return u.String()
}

// adminDB opens a connection to the "postgres" database of the test server.
func adminDB(t *testing.T, pgURL string) *sql.DB {
	t.Helper()
	u, err := url.Parse(pgURL)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/postgres"
	db, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

type pgconnNotification = pgconn.Notification

func contextWithTimeout(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}
