//go:build postgres

package core

import (
	"database/sql"
	"errors"

	"github.com/pocketbase/dbx"
)

// settingsInsertLockID serializes the first insert of the settings row
// ("pgpbsett" as int64).
const settingsInsertLockID int64 = 0x7067706273657474

// saveInitialSettings persists the current app settings when none are
// stored. Two instances starting cold against the same database both see no
// row; without the lock the second insert fails on the primary key and its
// start fails. Under the lock the second one finds the row and loads it.
func saveInitialSettings(app *BaseApp) error {
	storedMeanwhile := false

	err := app.RunInTransaction(func(txApp App) error {
		_, err := txApp.DB().NewQuery("SELECT pg_advisory_xact_lock({:id})").Bind(dbx.Params{"id": schemaLockID(txApp, settingsInsertLockID)}).Execute()
		if err != nil {
			return err
		}

		param := &Param{}
		err = txApp.ModelQuery(param).Model(paramsKeySettings, param)
		if err == nil {
			storedMeanwhile = true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		// force insert in case the param entry was deleted manually after application start
		app.Settings().MarkAsNew()
		return txApp.Save(app.Settings())
	})
	if err != nil {
		return err
	}

	if storedMeanwhile {
		return app.ReloadSettings()
	}

	return nil
}
