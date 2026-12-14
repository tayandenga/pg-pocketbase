//go:build !postgres

package core

// saveInitialSettings persists the current app settings when none are stored.
func saveInitialSettings(app *BaseApp) error {
	// force insert in case the param entry was deleted manually after application start
	app.Settings().MarkAsNew()
	return app.Save(app.Settings())
}
