//go:build postgres

package migrations

import (
	"fmt"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// paramsValueLockTimeout bounds the wait for the exclusive lock the
// conversion needs on _params, so a start behind a long transaction fails
// with 55P03 instead of hanging (and holding back every reader queued
// behind the ALTER).
const paramsValueLockTimeout = "10s"

// _params.value holds whatever PocketBase writes there: the settings JSON,
// or security.Encrypt output (base64, not JSON) when the encryption variable
// is set. Releases up to v0.40.6-pg.1 typed it JSON, which refused the
// encrypted form (22P02). The init migration now types it TEXT; this one
// converts databases created before that, once. It runs in the migrations
// transaction, under the migrations advisory lock, so of two instances
// starting together one converts and the other finds it applied. json ->
// text keeps the stored text as it was written.
func init() {
	core.SystemMigrations.Register(func(txApp core.App) error {
		var columnType string
		err := txApp.DB().NewQuery(`SELECT format_type(atttypid, atttypmod)
			FROM pg_attribute
			WHERE attrelid = to_regclass('"_params"') AND attname = 'value' AND NOT attisdropped`).Row(&columnType)
		if err != nil {
			return fmt.Errorf("_params.value type: %w", err)
		}
		if columnType == "text" {
			return nil
		}

		// the timeout applies to the ALTER only; later migrations in the
		// same transaction run with the setting they had
		var previous string
		if err := txApp.DB().NewQuery("SELECT current_setting('lock_timeout')").Row(&previous); err != nil {
			return err
		}
		if err := setLocalLockTimeout(txApp, paramsValueLockTimeout); err != nil {
			return err
		}

		_, err = txApp.DB().NewQuery(`ALTER TABLE "_params" ALTER COLUMN "value" TYPE TEXT USING "value"::text`).Execute()
		if err != nil {
			return fmt.Errorf("convert _params.value from %s to text: %w", columnType, err)
		}

		return setLocalLockTimeout(txApp, previous)
	}, func(txApp core.App) error {
		// No way back: encrypted settings are not JSON, and TEXT holds
		// everything the JSON column held.
		return nil
	}, "1640988001_params_value_text_postgres.go")
}

func setLocalLockTimeout(txApp core.App, value string) error {
	_, err := txApp.DB().NewQuery("SELECT set_config('lock_timeout', {:v}, true)").
		Bind(dbx.Params{"v": value}).Execute()
	return err
}
