//go:build !postgres

package core

// Settings returns the loaded app settings.
func (app *BaseApp) Settings() *Settings {
	return app.settings
}

// installSettingsParam loads the stored settings into the app ones.
func installSettingsParam(app *BaseApp, e *SettingsReloadEvent, param *Param) error {
	return e.App.Settings().loadParam(e.App, param)
}
