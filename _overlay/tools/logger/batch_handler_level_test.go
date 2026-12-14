package logger

import (
	"context"
	"log/slog"
	"sync"
	"testing"
)

// SetLevel runs on every settings reload while requests keep logging; run with -race.
func TestBatchHandlerSetLevelWhileLogging(t *testing.T) {
	h := NewBatchHandler(BatchOptions{
		WriteFunc: func(ctx context.Context, logs []*Log) error { return nil },
	})
	l := slog.New(h)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 500; j++ {
				l.Info("request")
			}
		}()
	}
	for j := 0; j < 500; j++ {
		h.SetLevel(slog.Level(j%2) * slog.LevelWarn)
	}
	wg.Wait()
}
