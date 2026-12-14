//go:build postgres

package core

import "sync"

// settingsReloadLocks holds one mutex per app (*BaseApp -> *sync.Mutex).
var settingsReloadLocks sync.Map

// lockSettingsReload serializes the loading part of ReloadSettings per app.
//
// With several replicas the bridge reloads settings from its LISTEN
// goroutines while a request that saved the settings reloads them through
// the save hook. The reload hooks (logger, auto backups) read the settings
// fields while the other reload is still decoding into them. The lock is
// taken before the stored settings are read, so the reload that installs
// last has also read last.
//
// The mutex is not re-entrant: an OnSettingsReload hook that saves the
// settings waits on itself, because the save reloads them again.
func lockSettingsReload(app *BaseApp) (unlock func()) {
	mu, _ := settingsReloadLocks.LoadOrStore(app, &sync.Mutex{})
	m := mu.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}
