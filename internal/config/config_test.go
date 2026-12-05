package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadAgentDefaultsAndFallbackDisabled(t *testing.T) {
	t.Setenv("NERV_LLM_FALLBACK_MODEL", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AgentMaxRounds != 4 || cfg.AgentMaxToolCalls != 6 || cfg.AgentMaxTokens != 12000 || cfg.AgentToolConcurrency != 2 {
		t.Fatalf("unexpected defaults: %#v", cfg)
	}
	if cfg.NotificationDebounce.String() != "2m0s" {
		t.Fatalf("notification debounce = %s", cfg.NotificationDebounce)
	}
	if cfg.AdmissionMaxConcurrent != 2 || cfg.AdmissionAskPerMinute != 6 || cfg.AdmissionAlertPerMinute != 30 || cfg.AdmissionDetectorPerMinute != 30 || cfg.AdmissionDailyMaxTokens != 240000 {
		t.Fatalf("unexpected admission defaults: %#v", cfg)
	}
	if cfg.LLMFallbackModel != "" {
		t.Fatalf("fallback model = %q, want disabled", cfg.LLMFallbackModel)
	}
	if cfg.QualityDecisionName != "" || cfg.QualityDecisionVersion != "v1" {
		t.Fatalf("unexpected quality decision defaults: name=%q version=%q", cfg.QualityDecisionName, cfg.QualityDecisionVersion)
	}
	if cfg.ToolRouteDecisionName != "" || cfg.ToolRouteDecisionVersion != "v1" {
		t.Fatalf("unexpected tool-route decision defaults: name=%q version=%q", cfg.ToolRouteDecisionName, cfg.ToolRouteDecisionVersion)
	}
	if cfg.DetectionFluxEnabled {
		t.Fatal("Flux detection enabled by default")
	}
}

func TestLoadReadsUIURL(t *testing.T) {
	t.Setenv("NERV_UI_URL", "  https://nerv.example.com/  ")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.UIURL != "https://nerv.example.com/" {
		t.Fatalf("UI URL = %q", cfg.UIURL)
	}
}

func TestLoadEnablesFluxDetectionExplicitly(t *testing.T) {
	t.Setenv("NERV_DETECTION_FLUX_ENABLED", "true")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.DetectionFluxEnabled {
		t.Fatal("Flux detection was not enabled")
	}
}

func TestLoadRejectsUnsafeAgentConfiguration(t *testing.T) {
	tests := []struct {
		key   string
		value string
	}{
		{key: "NERV_AGENT_MAX_ROUNDS", value: "0"},
		{key: "NERV_AGENT_TIMEOUT", value: "0s"},
		{key: "NERV_AGENT_TIMEOUT", value: "16m"},
		{key: "NERV_AGENT_TOOL_CONCURRENCY", value: "99"},
		{key: "NERV_AGENT_MAX_TOOL_OUTPUT_BYTES", value: "128"},
		{key: "NERV_AGENT_MAX_COST_USD", value: "1"},
		{key: "NERV_AGENT_INPUT_PRICE_PER_MILLION_TOKENS_USD", value: "NaN"},
		{key: "NERV_ADMISSION_MAX_CONCURRENT", value: "65"},
		{key: "NERV_ADMISSION_LEASE_TTL", value: "30s"},
		{key: "NERV_ADMISSION_DAILY_MAX_TOKENS", value: "100000001"},
		{key: "NERV_ADMISSION_DAILY_MAX_COST_USD", value: "1"},
		{key: "NERV_UI_URL", value: "not-a-url"},
		{key: "NERV_UI_URL", value: "ftp://nerv.example.com"},
		{key: "NERV_UI_URL", value: "https://user:secret@nerv.example.com"},
		{key: "NERV_UI_URL", value: "https://nerv.example.com/?token=secret"},
		{key: "NERV_QUALITY_DECISION_NAME", value: "investigation-quality"},
		{key: "NERV_TOOL_ROUTE_DECISION_NAME", value: "investigation-tool-route"},
	}
	for _, test := range tests {
		t.Run(test.key+"="+test.value, func(t *testing.T) {
			t.Setenv(test.key, test.value)
			if _, err := Load(); err == nil {
				t.Fatalf("%s=%s was accepted", test.key, test.value)
			}
		})
	}
}

func TestLoadGitOpsTargets(t *testing.T) {
	t.Setenv("NERV_GITOPS_REPOSITORY", "mvaldes14/k8s-apps")
	t.Setenv("NERV_GITOPS_TARGETS_JSON", `[{"id":"checkout","path":"apps/checkout.yaml","resource":{"api_version":"apps/v1","kind":"Deployment","namespace":"apps","name":"checkout"}}]`)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Remediation.Executor != "gitops" || cfg.Remediation.Repository != "mvaldes14/k8s-apps" || len(cfg.Remediation.Targets) != 1 {
		t.Fatalf("remediation config = %+v", cfg.Remediation)
	}
}

func TestLoadKubernetesRemediationTargets(t *testing.T) {
	t.Setenv("NERV_REMEDIATION_EXECUTOR", "kubernetes")
	t.Setenv("NERV_REMEDIATION_TARGETS_JSON", `[{"id":"checkout","resource":{"api_version":"apps/v1","kind":"Deployment","namespace":"apps","name":"checkout"}}]`)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Remediation.Executor != "kubernetes" || cfg.Remediation.Targets[0].Path != "apps/deployment/checkout" {
		t.Fatalf("remediation config = %+v", cfg.Remediation)
	}
}

func TestLoadRejectsPartialGitOpsConfiguration(t *testing.T) {
	t.Setenv("NERV_GITOPS_REPOSITORY", "mvaldes14/k8s-apps")
	if _, err := Load(); err == nil {
		t.Fatal("partial GitOps configuration accepted")
	}
}

func TestLoadYAMLPrecedenceAndSecretReferences(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nerv.yaml")
	if err := os.WriteFile(path, []byte(`version: 1
llm:
  endpoint: http://yaml-agentgateway
  model: yaml-model
  auth:
    token_env: YAML_TOKEN
agent:
  max_rounds: 9
  timeout: 45s
notification:
  debounce: 5m
mcp:
  servers:
    observability:
      transport: streamable_http
      url: https://mcp.example.com/mcp
      auth:
        token_env: MCP_TOKEN
      tools:
        allow: [query_metrics]
      timeout: 15s
      max_output_bytes: 4096
`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NERV_CONFIG_FILE", path)
	t.Setenv("YAML_TOKEN", "yaml-secret")
	t.Setenv("MCP_TOKEN", "mcp-secret")
	t.Setenv("NERV_LLM_MODEL", "env-model")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLMModel != "env-model" || cfg.AgentgatewayURL != "http://yaml-agentgateway" || cfg.AgentMaxRounds != 9 || cfg.NotificationDebounce.String() != "5m0s" {
		t.Fatalf("unexpected merged config: %#v", cfg)
	}
	if cfg.AgentgatewayToken != "yaml-secret" {
		t.Fatalf("llm token = %q", cfg.AgentgatewayToken)
	}
	server := cfg.MCPServers["observability"]
	if server.TokenEnv != "MCP_TOKEN" || server.TimeoutSeconds != 15 || len(server.AllowedTools) != 1 {
		t.Fatalf("mcp server = %#v", server)
	}
}

func TestLoadRejectsMissingYAMLFile(t *testing.T) {
	t.Setenv("NERV_CONFIG_FILE", filepath.Join(t.TempDir(), "missing.yaml"))
	if _, err := Load(); err == nil {
		t.Fatal("missing config file accepted")
	}
}

func TestLoadRejectsUnknownAndDuplicateYAMLKeys(t *testing.T) {
	for name, body := range map[string]string{
		"unknown":   "version: 1\nwat: true\n",
		"duplicate": "version: 1\nversion: 1\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "nerv.yaml")
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("NERV_CONFIG_FILE", path)
			if _, err := Load(); err == nil {
				t.Fatal("invalid YAML accepted")
			}
		})
	}
}

func TestSanitizedSettingsNeverContainsSecrets(t *testing.T) {
	secret := "do-not-expose"
	cfg := Config{LLMModel: "model", AgentMaxRounds: 4, AgentgatewayToken: secret, MCPServers: map[string]MCPServer{
		"docs": {URL: "https://mcp.example.com", TokenEnv: "DOCS_TOKEN"},
	}}
	settings := cfg.SanitizedSettings()
	if !settings.MCPServers["docs"].Token.Configured {
		t.Fatal("token status not reported")
	}
	encoded, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), secret) || strings.Contains(string(encoded), "DOCS_TOKEN") {
		t.Fatalf("secret data leaked: %s", encoded)
	}
}

func TestLoadRejectsFallbackEqualToPrimary(t *testing.T) {
	t.Setenv("NERV_LLM_MODEL", "same")
	t.Setenv("NERV_LLM_FALLBACK_MODEL", "same")
	if _, err := Load(); err == nil {
		t.Fatal("fallback equal to primary was accepted")
	}
}
