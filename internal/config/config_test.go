package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestLoadAgentDefaultsAndFallbackDisabled(t *testing.T) {
	t.Setenv("NERV_LLM_FALLBACK_MODEL", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AgentMaxRounds != 4 || cfg.AgentMaxToolCalls != 6 || cfg.AgentMaxTokens != 12000 || cfg.AgentFinalAnswerReserveTokens != 2048 || cfg.AgentToolConcurrency != 2 {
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
	if cfg.DetectionFluxEnabled {
		t.Fatal("Flux detection enabled by default")
	}
}

func TestLoadIgnoresRemovedDecisionGatewaySettings(t *testing.T) {
	for _, key := range []string{
		"NERV_DECISION_GATEWAY_URL", "NERV_DECISION_GATEWAY_TOKEN", "NERV_DECISION_NAME",
		"NERV_DECISION_VERSION", "NERV_QUALITY_DECISION_NAME", "NERV_QUALITY_DECISION_VERSION",
	} {
		t.Setenv(key, "obsolete-value")
	}
	if _, err := Load(); err != nil {
		t.Fatalf("obsolete settings affected configuration: %v", err)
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

func clearLLMConnectionEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{"NERV_LLM_ENDPOINT", "NERV_LLM_TOKEN", "NERV_AGENTGATEWAY_URL", "NERV_AGENTGATEWAY_TOKEN"} {
		t.Setenv(key, "")
	}
}

func TestLLMConnectionEnvAliasPrecedence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nerv.yaml")
	if err := os.WriteFile(path, []byte(`version: 1
llm:
  endpoint: https://yaml.example
  auth:
    token_env: TEST_LLM_TOKEN_REF
`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                        string
		legacyEndpoint, legacyToken string
		endpoint, token             string
		wantEndpoint, wantToken     string
	}{
		{name: "YAML fallback", wantEndpoint: "https://yaml.example", wantToken: "yaml-token"},
		{name: "legacy overrides YAML", legacyEndpoint: "https://legacy.example", legacyToken: "legacy-token", wantEndpoint: "https://legacy.example", wantToken: "legacy-token"},
		{name: "canonical overrides YAML", endpoint: "https://llm.example", token: "llm-token", wantEndpoint: "https://llm.example", wantToken: "llm-token"},
		{name: "canonical wins over legacy", legacyEndpoint: "https://legacy.example", legacyToken: "legacy-token", endpoint: "https://llm.example", token: "llm-token", wantEndpoint: "https://llm.example", wantToken: "llm-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NERV_AGENTGATEWAY_URL", tc.legacyEndpoint)
			t.Setenv("NERV_AGENTGATEWAY_TOKEN", tc.legacyToken)
			t.Setenv("NERV_LLM_ENDPOINT", tc.endpoint)
			t.Setenv("NERV_LLM_TOKEN", tc.token)
			// An overridden YAML reference must not be required or resolved.
			t.Setenv("TEST_LLM_TOKEN_REF", "")
			if tc.token == "" && tc.legacyToken == "" {
				t.Setenv("TEST_LLM_TOKEN_REF", "yaml-token")
			}
			cfg, err := LoadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.LLMEndpoint != tc.wantEndpoint || cfg.LLMToken != tc.wantToken {
				t.Fatal("incorrect endpoint or token precedence")
			}
			if os.Getenv("NERV_LLM_TOKEN") != tc.token || os.Getenv("NERV_AGENTGATEWAY_TOKEN") != tc.legacyToken {
				t.Fatal("configuration load modified token environment variables")
			}
		})
	}
}

func TestLoadYAMLPrecedenceAndSecretReferences(t *testing.T) {
	clearLLMConnectionEnv(t)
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
	if cfg.LLMModel != "env-model" || cfg.LLMEndpoint != "http://yaml-agentgateway" || cfg.AgentMaxRounds != 9 || cfg.NotificationDebounce.String() != "5m0s" {
		t.Fatalf("unexpected merged config: %#v", cfg)
	}
	if cfg.LLMToken != "yaml-secret" {
		t.Fatalf("llm token = %q", cfg.LLMToken)
	}
	if got := os.Getenv("NERV_AGENTGATEWAY_TOKEN"); got != "" {
		t.Fatalf("configuration loading mutated NERV_AGENTGATEWAY_TOKEN: %q", got)
	}
	if got := os.Getenv("YAML_TOKEN"); got != "yaml-secret" {
		t.Fatalf("configuration loading mutated referenced secret: %q", got)
	}
	server := cfg.MCPServers["observability"]
	if server.TokenEnv != "MCP_TOKEN" || server.TimeoutSeconds != 15 || len(server.AllowedTools) != 1 {
		t.Fatalf("mcp server = %#v", server)
	}
}

func TestExampleConfigLoads(t *testing.T) {
	clearLLMConnectionEnv(t)
	for _, key := range []string{
		"NERV_ADDR", "NERV_HTTP_TIMEOUT", "KUBECONFIG", "NERV_LLM_PROVIDER", "NERV_AGENTGATEWAY_URL", "NERV_LLM_MODEL", "NERV_LLM_FALLBACK_MODEL", "NERV_AGENT_MAX_ROUNDS", "NERV_AGENT_MAX_TOOL_CALLS", "NERV_AGENT_TIMEOUT", "NERV_AGENT_MAX_TOKENS", "NERV_AGENT_FINAL_ANSWER_RESERVE_TOKENS", "NERV_AGENT_TOOL_CONCURRENCY", "NERV_AGENT_MODEL_TIMEOUT", "NERV_AGENT_TOOL_TIMEOUT", "NERV_AGENT_MAX_EVIDENCE_BYTES", "NERV_AGENT_MAX_TOOL_OUTPUT_BYTES", "NERV_AGENT_MAX_COST_USD", "NERV_AGENT_INPUT_PRICE_PER_MILLION_TOKENS_USD", "NERV_AGENT_OUTPUT_PRICE_PER_MILLION_TOKENS_USD", "NERV_ADMISSION_MAX_CONCURRENT", "NERV_ADMISSION_LEASE_TTL", "NERV_ADMISSION_ASK_PER_MINUTE", "NERV_ADMISSION_ALERT_PER_MINUTE", "NERV_ADMISSION_DETECTOR_PER_MINUTE", "NERV_ADMISSION_DAILY_MAX_TOKENS", "NERV_ADMISSION_DAILY_MAX_COST_USD", "NERV_DETECTION_ENABLED", "NERV_DETECTION_FLUX_ENABLED", "NERV_DETECTION_PERSISTENCE", "NERV_DETECTION_COOLDOWN", "NERV_DETECTION_RESYNC", "NERV_DETECTION_WORKERS", "NERV_DETECTION_QUEUE_CAPACITY", "NERV_DETECTION_RESTART_THRESHOLD", "NERV_DETECTION_RESTART_WINDOW", "NERV_DETECTION_NAMESPACES", "NERV_DETECTION_MAINTENANCE_ANNOTATION", "NERV_GOTIFY_URL", "NERV_UI_URL", "NERV_NOTIFICATION_DEBOUNCE", "NERV_REMEDIATION_EXECUTOR", "NERV_REMEDIATION_TARGETS_JSON", "NERV_GITOPS_TARGETS_JSON", "NERV_GITOPS_REPOSITORY", "NERV_GITHUB_APP_ID", "NERV_GITHUB_APP_INSTALLATION_ID", "NERV_GITHUB_APP_PRIVATE_KEY", "NERV_GITHUB_BASE_BRANCH", "NERV_GITHUB_API_URL", "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_INSECURE",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("DATABASE_URL", "postgres://nerv:secret@db/nerv")
	t.Setenv("NERV_LLM_TOKEN", "test-token")
	t.Setenv("NERV_GOTIFY_TOKEN", "test-gotify-token")
	if _, err := LoadFile(filepath.Join("..", "..", "config.example.yaml")); err != nil {
		t.Fatal(err)
	}
}

func TestLoadFileAppliesTypedSectionsAndExplicitZeroValues(t *testing.T) {
	clearLLMConnectionEnv(t)
	path := filepath.Join(t.TempDir(), "nerv.yaml")
	body := `version: 1
server:
  addr: ":9090"
  http_timeout: 45s
database:
  url_env: TEST_DATABASE_URL
  kubeconfig: /tmp/kubeconfig
llm:
  provider: echo
  endpoint: http://llm.example
  model: test-model
  fallback_model: fallback-model
  auth:
    token_env: TEST_LLM_SECRET
agent:
  max_rounds: 8
  final_answer_reserve_tokens: 0
admission:
  max_concurrent: 3
  ask_per_minute: 7
detection:
  enabled: false
  flux_enabled: true
  namespaces: [apps, jobs]
notifications:
  gotify_url: http://gotify.example
  gotify_token_env: TEST_GOTIFY_SECRET
  ui_url: https://nerv.example
  debounce: 3m
remediation:
  executor: kubernetes
  targets:
    - id: app
      resource:
        api_version: apps/v1
        kind: Deployment
        namespace: apps
        name: app
telemetry:
  otlp_endpoint: http://otel.example:4317
  otlp_insecure: false
mcp:
  servers:
    observability:
      transport: streamable_http
      url: https://mcp.example/mcp
      auth:
        token_env: TEST_MCP_SECRET
      tools:
        allow: [query_metrics]
      timeout: 15s
      max_output_bytes: 4096
`
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"NERV_ADDR", "NERV_HTTP_TIMEOUT", "DATABASE_URL", "KUBECONFIG", "NERV_LLM_PROVIDER", "NERV_AGENTGATEWAY_URL", "NERV_LLM_MODEL", "NERV_LLM_FALLBACK_MODEL", "NERV_AGENT_MAX_ROUNDS", "NERV_AGENT_FINAL_ANSWER_RESERVE_TOKENS", "NERV_ADMISSION_MAX_CONCURRENT", "NERV_ADMISSION_ASK_PER_MINUTE", "NERV_DETECTION_ENABLED", "NERV_DETECTION_FLUX_ENABLED", "NERV_GOTIFY_URL", "NERV_GOTIFY_TOKEN", "NERV_UI_URL", "NERV_NOTIFICATION_DEBOUNCE", "NERV_REMEDIATION_EXECUTOR", "NERV_REMEDIATION_TARGETS_JSON", "NERV_GITOPS_TARGETS_JSON", "NERV_GITOPS_REPOSITORY", "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_INSECURE", "NERV_AGENTGATEWAY_TOKEN"} {
		t.Setenv(key, "")
	}
	t.Setenv("TEST_DATABASE_URL", "postgres://user:password@db/nerv")
	t.Setenv("TEST_LLM_SECRET", "llm-secret")
	t.Setenv("TEST_GOTIFY_SECRET", "gotify-secret")
	t.Setenv("TEST_MCP_SECRET", "mcp-secret")
	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Addr != ":9090" || cfg.HTTPTimeout != 45*time.Second || cfg.DatabaseURL != "postgres://user:password@db/nerv" || cfg.Kubeconfig != "/tmp/kubeconfig" {
		t.Fatalf("server/database config = %#v", cfg)
	}
	if cfg.LLMProvider != "echo" || cfg.LLMModel != "test-model" || cfg.LLMToken != "llm-secret" || cfg.AgentFinalAnswerReserveTokens != 0 {
		t.Fatalf("LLM/agent config = %#v", cfg)
	}
	if cfg.AdmissionMaxConcurrent != 3 || cfg.AdmissionAskPerMinute != 7 || cfg.DetectionEnabled || !cfg.DetectionFluxEnabled || !reflect.DeepEqual(cfg.DetectionNamespaces, []string{"apps", "jobs"}) {
		t.Fatalf("admission/detection config = %#v", cfg)
	}
	if cfg.GotifyToken != "gotify-secret" || cfg.NotificationDebounce != 3*time.Minute || cfg.OTLPInsecure || cfg.OTLPEndpoint != "http://otel.example:4317" {
		t.Fatalf("notification/telemetry config = %#v", cfg)
	}
	if cfg.Remediation.Executor != "kubernetes" || len(cfg.Remediation.Targets) != 1 || cfg.Remediation.Targets[0].Path != "apps/deployment/app" {
		t.Fatalf("remediation config = %#v", cfg.Remediation)
	}
	if got := os.Getenv("NERV_AGENTGATEWAY_TOKEN"); got != "" {
		t.Fatalf("loader changed process environment: %q", got)
	}
}

func TestEquivalentLegacyAndYAMLSettings(t *testing.T) {
	t.Setenv("NERV_CONFIG_FILE", "")
	legacy := map[string]string{
		"NERV_LLM_PROVIDER": "echo", "NERV_LLM_MODEL": "compat-model", "NERV_AGENT_MAX_ROUNDS": "8",
		"NERV_AGENT_TIMEOUT": "45s", "NERV_DETECTION_ENABLED": "true", "OTEL_EXPORTER_OTLP_INSECURE": "false",
	}
	for key, value := range legacy {
		t.Setenv(key, value)
	}
	legacyConfig, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	for key := range legacy {
		t.Setenv(key, "")
	}
	path := filepath.Join(t.TempDir(), "nerv.yaml")
	body := `version: 1
llm:
  provider: echo
  model: compat-model
agent:
  max_rounds: 8
  timeout: 45s
detection:
  enabled: true
telemetry:
  otlp_insecure: false
`
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	yamlConfig, err := LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if legacyConfig.LLMProvider != yamlConfig.LLMProvider || legacyConfig.LLMModel != yamlConfig.LLMModel || legacyConfig.AgentMaxRounds != yamlConfig.AgentMaxRounds || legacyConfig.AgentTimeout != yamlConfig.AgentTimeout || legacyConfig.DetectionEnabled != yamlConfig.DetectionEnabled || legacyConfig.OTLPInsecure != yamlConfig.OTLPInsecure {
		t.Fatalf("legacy and YAML configurations differ: legacy=%#v yaml=%#v", legacyConfig, yamlConfig)
	}
}

func TestLoadGitHubAppIDsFromYAMLAndPrivateKeyFromEnvironment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nerv.yaml")
	body := `version: 1
remediation:
  executor: gitops
  repository: example/apps
  targets:
    - id: app
      path: apps/app.yaml
      resource:
        api_version: apps/v1
        kind: Deployment
        namespace: apps
        name: app
  github_app:
    app_id: "12345"
    installation_id: "67890"
`
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NERV_GITHUB_APP_ID", "")
	t.Setenv("NERV_GITHUB_APP_INSTALLATION_ID", "")
	t.Setenv("NERV_GITHUB_APP_PRIVATE_KEY", "private-key-secret")
	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GitHubApp.AppID != "12345" || cfg.GitHubApp.InstallationID != "67890" || cfg.GitHubApp.PrivateKey != "private-key-secret" {
		t.Fatalf("GitHub App configuration = %#v", cfg.GitHubApp)
	}
}

func TestLoadMergesLegacyRemediationEnvironmentWithYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nerv.yaml")
	body := `version: 1
remediation:
  executor: gitops
  targets:
    - id: app
      path: apps/app.yaml
      resource:
        api_version: apps/v1
        kind: Deployment
        namespace: apps
        name: app
`
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NERV_REMEDIATION_EXECUTOR", "")
	t.Setenv("NERV_REMEDIATION_TARGETS_JSON", "")
	t.Setenv("NERV_GITOPS_TARGETS_JSON", "")
	t.Setenv("NERV_GITOPS_REPOSITORY", "example/apps")
	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Remediation.Executor != "gitops" || cfg.Remediation.Repository != "example/apps" || len(cfg.Remediation.Targets) != 1 {
		t.Fatalf("merged remediation config = %#v", cfg.Remediation)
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
		"unknown":             "version: 1\nwat: true\n",
		"duplicate":           "version: 1\nversion: 1\n",
		"unsupported-version": "version: 2\n",
		"multiple-documents":  "version: 1\n---\nversion: 1\n",
		"invalid-value":       "version: 1\nagent:\n  max_rounds: 0\n",
		"invalid-duration":    "version: 1\nserver:\n  http_timeout: someday\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("NERV_AGENT_MAX_ROUNDS", "")
			t.Setenv("NERV_HTTP_TIMEOUT", "")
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
	cfg := Config{LLMModel: "model", AgentMaxRounds: 4, LLMToken: secret, MCPServers: map[string]MCPServer{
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
