package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMCPOptInPolicy(t *testing.T) {
	const yaml = `version: 1
mcp:
  enabled: true
  servers:
    obs:
      transport: streamable_http
      url: https://mock.example/mcp
      revision: read-only-v1
      auth:
        token_env: NERV_TEST_UNSET_MCP_TOKEN
      tools:
        allow: [query]
`
	for _, tc := range []struct {
		name, old, replacement string
		wantEnabled, wantError bool
	}{
		{"explicit opt-in", "", "", true, false},
		{"backward-compatible default", "  enabled: true\n", "", false, false},
		{"explicit opt-out", "enabled: true", "enabled: false", false, false},
		{"no revision", "revision: read-only-v1", "", false, true},
		{"bad namespace", "    obs:", "    obs-path:", false, true},
		{"http", "https://", "http://", false, true},
		{"query", "/mcp", "/mcp?token=never", false, true},
		{"fragment", "/mcp", "/mcp#something", false, true},
		{"empty allowlist", "[query]", "[]", false, true},
		{"duplicate name", "[query]", "[query, query]", false, true},
		{"too many names", "[query]", "[query, first, second, third, fourth]", false, true},
		{"small output", "      tools:", "      max_output_bytes: 42\n      tools:", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NERV_TEST_UNSET_MCP_TOKEN", "")
			content := yaml
			if tc.old != "" {
				content = strings.Replace(content, tc.old, tc.replacement, 1)
			}
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadFile(path)
			if (err != nil) != tc.wantError || err == nil && cfg.MCPEnabled != tc.wantEnabled {
				t.Fatalf("unexpected MCP config: enabled=%v err=%v", cfg.MCPEnabled, err)
			}
		})
	}
}
