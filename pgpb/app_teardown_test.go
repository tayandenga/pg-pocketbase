package pgpb

import (
	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
)

// shutdownTestApp runs the terminate hooks before clearing the bootstrap
// state. The terminate hook closes PocketBase's notify-dir watcher; without
// it the watcher goroutine outlives the test and reads the db handles that
// ClearBootstrap resets.
func shutdownTestApp(app *pocketbase.PocketBase) {
	_ = app.OnTerminate().Trigger(&core.TerminateEvent{App: app})
	_ = app.ClearBootstrap()
}
