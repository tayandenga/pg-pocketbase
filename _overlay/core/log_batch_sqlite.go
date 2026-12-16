//go:build !postgres

package core

import (
	"encoding/json/v2"
	"log"

	"github.com/pocketbase/pocketbase/tools/types"
)

func sanitizeLogMessage(message string) string {
	return message[:min(len(message), defaultMaxLogMessageSize)]
}

func truncateLogData(raw []byte, limit int64) types.JSONMap[any] {
	data := types.JSONMap[any]{}
	// Preserve upstream streaming decode behavior for incomplete JSON.
	_ = json.Unmarshal(raw[:limit], &data)
	return data
}

func sanitizeLogJSON(raw []byte) ([]byte, error) { return raw, nil }

func saveBatchLog(txApp App, model *Log) error {
	if err := txApp.AuxSave(model); err != nil {
		log.Printf("Failed to write log id=%s level=%d (%T)", model.Id, model.Level, err)
	}
	return nil
}
