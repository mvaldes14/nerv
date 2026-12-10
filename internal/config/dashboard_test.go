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
		GotifyURL: "https://gotify.internal", DecisionGatewayURL: "https://decision.internal",
		LLMModel: "test-model", AdmissionDailyMaxTokens: 1000000,
	}
	data, err := json.Marshal(cfg.OperationalSettings())
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"auth-secret", "database-secret", "gateway-secret", "gotify-secret", "password", "internal.example", "gotify.internal", "decision.internal"} {
		if strings.Contains(string(data), secret) {
			t.Fatalf("exposed sensitive configuration: %s", secret)
		}
	}
	for _, expected := range []string{"test-model", "NERV_ADMISSION_DAILY_MAX_TOKENS", "1000000"} {
		if !strings.Contains(string(data), expected) {
			t.Fatalf("missing setting: %s", expected)
		}
	}
}
