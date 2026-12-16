package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestSafeErrors(t *testing.T) {
	const private = "private-value"
	t.Setenv("PG_URL", "postgres://"+private+"%")
	t.Setenv("PB_S3_SECRET", private)
	t.Setenv("PB_S3_FORCE_PATH_STYLE", private)
	for _, args := range [][]string{
		{"export", "--output", "output.zip"},
		{"export", "--output", "output.zip", "--s3"},
		{"import", "--force=" + private},
		{"export", "--" + private},
		{"export", "--output", "output.zip", "--pg-url-env", "NONEXISTENT_TEST_URL"},
	} {
		var out bytes.Buffer
		err := run(t.Context(), args, &out)
		if err == nil || strings.Contains(err.Error()+out.String(), private) {
			t.Fatal("expected a safe error")
		}
	}
}
