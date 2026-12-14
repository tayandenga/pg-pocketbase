//go:build postgres

package core

import (
	"sync"
	"sync/atomic"
)

// settingsSlots holds the current settings of each app
// (original *Settings -> *atomic.Pointer[Settings]).
//
// On PostgreSQL the bridge reloads the settings from its LISTEN goroutines
// on every _params change and after every LISTEN resume, while request
// goroutines read fields of app.Settings() without a lock. Decoding into the
// struct those readers hold is a data race, so a reload decodes into a fresh
// copy and installs it here instead.
//
// The key is the *Settings NewBaseApp put into app.settings. That field is
// never written again, so a transaction's copy of the app (createTxApp
// copies the BaseApp by value) finds the same slot.
var settingsSlots sync.Map

// Settings returns the loaded app settings.
//
// The returned settings are replaced, not changed, by a reload. Do not keep
// the pointer beyond one use, and do not change its fields while other
// goroutines read them: change a Clone() and save that.
func (app *BaseApp) Settings() *Settings {
	if slot, ok := settingsSlots.Load(app.settings); ok {
		return slot.(*atomic.Pointer[Settings]).Load()
	}
	return app.settings
}

// installSettingsParam loads the stored settings into a copy of the
// current ones and makes the copy current. It runs under the settings
// reload lock (lockSettingsReload), so installs do not interleave.
func installSettingsParam(app *BaseApp, e *SettingsReloadEvent, param *Param) error {
	fresh := &Settings{}
	if err := fresh.Merge(app.Settings()); err != nil {
		return err
	}
	if err := fresh.loadParam(e.App, param); err != nil {
		return err
	}

	slot, _ := settingsSlots.LoadOrStore(app.settings, new(atomic.Pointer[Settings]))
	slot.(*atomic.Pointer[Settings]).Store(fresh)
	return nil
}
