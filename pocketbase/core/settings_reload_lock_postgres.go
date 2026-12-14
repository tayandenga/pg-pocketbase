//go:build postgres

package core

import "sync"

// settingsReloadLocks holds one mutex per app (*Settings -> *sync.Mutex),
// keyed by the *Settings NewBaseApp put into app.settings. A reload installs
// a new *Settings (see settings_access_postgres.go) but never writes that
// field, and a transaction runs on a copy of the app (createTxApp) that
// carries the same value, so a reload through the copy and a reload through
// the app take the same mutex.
var settingsReloadLocks sync.Map

// lockSettingsReload serializes ReloadSettings per app and its
// transaction copies.
//
// With several replicas the bridge reloads settings from its LISTEN
// goroutines while a request that saved the settings reloads them through
// the save hook. The reload hooks (logger, auto backups) read the settings
// fields while the other reload is still decoding into them. The lock is
// taken before the stored settings are read, so the reload that installs
// last has also read last.
//
// The mutex is not re-entrant: an OnSettingsReload hook that saves the
// settings waits on itself, because the save reloads them again. Settings
// saved inside a transaction reload after the commit, outside it.
func lockSettingsReload(app *BaseApp) (unlock func()) {
	mu, _ := settingsReloadLocks.LoadOrStore(app.settings, &sync.Mutex{})
	m := mu.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}
