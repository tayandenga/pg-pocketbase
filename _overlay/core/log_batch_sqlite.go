//go:build !postgres

package core

import "log"

func sanitizeLogMessage(message string) string   { return message }
func sanitizeLogJSON(raw []byte) ([]byte, error) { return raw, nil }

func saveBatchLog(txApp App, model *Log) error {
	if err := txApp.AuxSave(model); err != nil {
		log.Printf("Failed to write log id=%s level=%d (%T)", model.Id, model.Level, err)
	}
	return nil
}
