package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/mvaldes14/nerv/internal/housekeeping"
)

func TestRunRetentionDispatchPropagatesErrors(t *testing.T) {
	t.Setenv("NERV_CONFIG_FILE", "")
	t.Setenv("DATABASE_URL", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")

	// A disabled run returns before trying to connect. Status needs a database
	// and must propagate a connection setup error to the top-level CLI.
	if err := run([]string{"nerv", "retention", "run"}); !errors.Is(err, housekeeping.ErrDisabled) {
		t.Fatalf("run error = %v, want %v", err, housekeeping.ErrDisabled)
	}
	if err := run([]string{"nerv", "retention", "status"}); err == nil || !strings.Contains(err.Error(), "DATABASE_URL is required") {
		t.Fatalf("status error = %v, want missing DATABASE_URL error", err)
	}
}
