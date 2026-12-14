//go:build !postgres

package core

// lockSettingsReload is a no-op on SQLite (upstream behaviour).
func lockSettingsReload(app *BaseApp) (unlock func()) {
	return func() {}
}
