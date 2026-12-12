package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestOperationalSettingsRedactSecretsAndURLs(t *testing.T) {
	cfg := Config{
		AuthToken: "auth-secret", DatabaseURL: "database-secret", AgentgatewayToken: "gateway-secret",
		AgentgatewayURL: "https://user:password@internal.example", GotifyToken: "gotify-secret",
		GotifyURL: "https://gotify.internal",
		LLMModel:  "test-model", AdmissionDailyMaxTokens: 1000000,
	}
	cfg.GitHubApp.AppID = "app-id"
	cfg.GitHubApp.InstallationID = "installation-id"
	cfg.GitHubApp.PrivateKey = "github-private-key"
	data, err := json.Marshal(cfg.OperationalSettings())
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"auth-secret", "database-secret", "gateway-secret", "gotify-secret", "github-private-key", "app-id", "installation-id", "password", "internal.example", "gotify.internal"} {
		if strings.Contains(string(data), secret) {
			t.Fatalf("exposed sensitive configuration: %s", secret)
		}
	}
	for _, expected := range []string{"test-model", "admission.daily_max_tokens", "1000000", "server.addr", "llm.model", "telemetry.otlp_insecure"} {
		if !strings.Contains(string(data), expected) {
			t.Fatalf("missing setting: %s", expected)
		}
	}
	for _, obsolete := range []string{"NERV_DECISION_GATEWAY_URL", "NERV_DECISION_NAME", "NERV_QUALITY_DECISION_NAME"} {
		if strings.Contains(string(data), obsolete) {
			t.Fatalf("exposed obsolete setting: %s", obsolete)
		}
	}
}
