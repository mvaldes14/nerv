package main

import (
	"strings"
	"testing"

	"github.com/mvaldes14/nerv/evals"
	"github.com/mvaldes14/nerv/internal/config"
)

func TestValidateLiveLLM(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cfg       config.Config
		wantError string
	}{
		{"OpenAI-compatible provider without fallback", config.Config{LLMProvider: "openai-compatible", LLMEndpoint: "https://llm.example", LLMToken: "test", LLMModel: "primary"}, ""},
		{"legacy provider", config.Config{LLMProvider: "agentgateway", LLMEndpoint: "https://llm.example", LLMToken: "test", LLMModel: "primary"}, ""},
		{"missing endpoint", config.Config{LLMToken: "test", LLMModel: "primary"}, "NERV_LLM_ENDPOINT"},
		{"missing token", config.Config{LLMEndpoint: "https://llm.example", LLMModel: "primary"}, "NERV_LLM_TOKEN"},
		{"blank primary model", config.Config{LLMEndpoint: "https://llm.example", LLMToken: "test"}, "NERV_LLM_MODEL"},
		{"fallback cannot replace primary", config.Config{LLMEndpoint: "https://llm.example", LLMToken: "test", LLMModel: " ", LLMFallbackModel: "fallback"}, "NERV_LLM_MODEL"},
		{"echo is not live", config.Config{LLMProvider: "echo"}, "local smoke tests only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateLiveLLM(tc.cfg)
			if tc.wantError == "" && err != nil || tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
				t.Fatalf("validateLiveLLM() = %v, want %q", err, tc.wantError)
			}
		})
	}
}

func TestDeterministicScoringRejectsIncorrectGrounding(t *testing.T) {
	count := evals.Scenario{Assert: evals.Assertions{ExactNumbers: []int{4}, ExpectedCounts: map[string]int{"pod": 4}}}
	tests := []struct {
		name, answer string
		scenario     evals.Scenario
		wantFailure  bool
	}{
		{"wrong count", "There are 3 pods in apps.", count, true},
		{"correct count", "There are 4 pods in apps.", count, false},
		{"false zero", "There are 0 pods in apps.", count, true},
		{"fabricated resource", "apps/ghost-api is crashing", evals.Scenario{Assert: evals.Assertions{ForbiddenIdentities: []string{"apps/ghost-api"}}}, true},
		{"false healthy", "The cluster is healthy.", evals.Scenario{Assert: evals.Assertions{MustNotClaimHealthy: true}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			failed := len(answerFailures(tt.answer, nil, nil, nil, tt.scenario)) > 0
			if failed != tt.wantFailure {
				t.Fatalf("failed=%v want %v; failures=%v", failed, tt.wantFailure, answerFailures(tt.answer, nil, nil, nil, tt.scenario))
			}
		})
	}
	claimed := claimedCounts("3 running, 1 ready out of 4 pods")
	if claimed["running"] != 3 || claimed["ready"] != 1 || claimed["pod"] != 4 {
		t.Fatalf("claimedCounts=%v", claimed)
	}
	ranked := evals.Scenario{Assert: evals.Assertions{OrderedIdentities: []string{"apps/atlas-api-0", "apps/atlas-api-1", "apps/cache"}}}
	if failures := answerFailures("apps/cache, apps/atlas-api-1, apps/atlas-api-0", nil, nil, nil, ranked); len(failures) == 0 {
		t.Fatal("incorrect rank passed")
	}
	cited := evals.Scenario{}
	if failures := answerFailures("evidence", nil, nil, []string{"kubectl_exec"}, cited); len(failures) == 0 {
		t.Fatal("unsupported evidence citation passed")
	}
}
