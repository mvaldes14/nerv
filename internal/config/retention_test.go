package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func retentionConfigFile(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "nerv.yaml")
	if err := os.WriteFile(path, []byte("version: 1\n"+contents), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRetentionDefaultsAndEffectiveSettings(t *testing.T) {
	cfg, err := LoadFile(retentionConfigFile(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	if want := (Retention{Interval: 24 * time.Hour, Investigations: 2160 * time.Hour, Conversations: 2160 * time.Hour, BatchSize: 100}); cfg.Retention != want {
		t.Fatalf("got default %+v, want %+v", cfg.Retention, want)
	}
	cfg, err = LoadFile(retentionConfigFile(t, "retention:\n  enabled: true\n  interval: 1.5d\n  investigations: 30d\n  conversations: 0\n  batch_size: 5\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := RetentionSettings{Enabled: true, Interval: "36h0m0s", Investigations: "720h0m0s", Conversations: "0s", BatchSize: 5}
	if got := cfg.SanitizedSettings().Retention; got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	count := 0
	for _, setting := range cfg.OperationalSettings() {
		if setting.Group == "retention" {
			count++
		}
	}
	if count != 5 {
		t.Fatalf("got %d operational retention settings, want 5", count)
	}
}

func TestRetentionValidatesEvenWhenDisabled(t *testing.T) {
	for _, tc := range []struct{ yaml, field string }{
		{"interval: 0s", "interval"}, {"interval: -1h", "interval"}, {"interval: 1day", "interval"},
		{"investigations: -1h", "investigations"}, {"investigations: 99999999d", "investigations"},
		{"conversations: someday", "conversations"}, {"conversations: -1d", "conversations"},
		{"batch_size: 0", "batch_size"}, {"batch_size: 1001", "batch_size"},
	} {
		t.Run(tc.yaml, func(t *testing.T) {
			_, err := LoadFile(retentionConfigFile(t, "retention:\n  enabled: false\n  "+tc.yaml+"\n"))
			if err == nil || !strings.Contains(err.Error(), "retention."+tc.field) {
				t.Fatalf("expected error for retention.%s, got %v", tc.field, err)
			}
		})
	}
}
