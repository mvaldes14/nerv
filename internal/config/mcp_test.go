package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMCPPlainHTTPRequiresOptInAndNoAuth(t *testing.T) {
	const yaml = `version: 1
mcp:
  enabled: true
  servers:
    obs:
      transport: streamable_http
      url: %s
      revision: read-only-v1
      tools:
        allow: [query]
%s`
	for _, tc := range []struct {
		name, endpoint, extra, wantErr string
		wantInsecure                   bool
	}{
		{"plain HTTP defaults to off", "http://mock.example/mcp", "", "requires HTTPS unless insecure is true", false},
		{"explicit opt-out", "http://mock.example/mcp", "      insecure: false\n", "requires HTTPS unless insecure is true", false},
		{"plain HTTP opt-in", "http://mock.example/mcp", "      insecure: true\n", "", true},
		{"reject bearer config on HTTP", "http://mock.example/mcp", "      insecure: true\n      auth:\n        token_env: MOCK_MCP_TOKEN\n", "auth.token_env requires HTTPS", false},
		{"reject userinfo on HTTP", "http://user:secret@mock.example/mcp", "      insecure: true\n", "URL without credentials", false},
		{"reject query on HTTP", "http://mock.example/mcp?token=secret", "      insecure: true\n", "must not contain a query", false},
		{"keep HTTPS with bearer auth", "https://mock.example/mcp", "      auth:\n        token_env: MOCK_MCP_TOKEN\n", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, fmt.Appendf(nil, yaml, tc.endpoint, tc.extra), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadFile(path)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("want %q, got %v", tc.wantErr, err)
				}
			} else if err != nil || cfg.MCPServers["obs"].AllowInsecureHTTP != tc.wantInsecure {
				t.Fatalf("unexpected config: allow HTTP=%v, err=%v", cfg.MCPServers["obs"].AllowInsecureHTTP, err)
			}
		})
	}
}

func TestDisabledMCPRejectsURLQueryAndFragment(t *testing.T) {
	for _, suffix := range []string{"?", "?key=value", "#", "#fragment"} {
		t.Run(suffix, func(t *testing.T) {
			const template = `version: 1
mcp:
  enabled: false
  servers:
    obs:
      transport: streamable_http
      url: %q
`
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, fmt.Appendf(nil, template, "https://mock.example/mcp"+suffix), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadFile(path); err == nil || !strings.Contains(err.Error(), "must not contain a query or fragment") {
				t.Fatalf("expected malformed URL to be rejected even when MCP is off, got %v", err)
			}
		})
	}
}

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
		{"five tool names", "[query]", "[query, first, second, third, fourth]", true, false},
		{"too many names", "[query]", "[query, first, second, third, fourth, fifth, sixth, seventh, eighth]", false, true},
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
