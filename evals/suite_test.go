package evals

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/mvaldes14/nerv/internal/investigation"
)

// TestOfflineScenarioContract exercises production Kubernetes tool executor
// with fake clients only. This contract is shared with the opt-in live runner.
func TestOfflineScenarioContract(t *testing.T) {
	s, err := LoadSuite()
	if err != nil {
		t.Fatal(err)
	}
	if s.FixtureVersion != "kubernetes-v1" || len(s.Questions) == 0 {
		t.Fatalf("invalid fixture contract: %#v", s)
	}
	for _, tc := range s.Questions {
		if tc.Unsupported || tc.Tool == "" {
			continue
		}
		t.Run(tc.ID, func(t *testing.T) {
			client := NewFixtureForScenario(tc.MetricsUnavailable, tc.RBACDenied, tc.MetricsEmpty)
			args, err := json.Marshal(tc.Arguments)
			if err != nil {
				t.Fatal(err)
			}
			result := client.Execute(context.Background(), investigation.ToolCall{ID: tc.ID, Function: investigation.ToolCallFunction{Name: tc.Tool, Arguments: string(args)}})
			if tc.Assert.MustError {
				if result.Error == "" {
					t.Fatalf("expected tool error, got: %s", result.Content)
				}
				for _, want := range tc.Assert.Contains {
					if !strings.Contains(strings.ToLower(result.Error+result.Content), strings.ToLower(want)) {
						t.Errorf("error %q missing %q", result.Error, want)
					}
				}
				return
			}
			if result.Error != "" {
				t.Errorf("unexpected error: %s", result.Error)
				return
			}
			var envelope struct {
				Result map[string]any `json:"result"`
			}
			if err := json.Unmarshal([]byte(result.Content), &envelope); err != nil {
				t.Fatalf("invalid tool JSON: %v", err)
			}
			if tc.Assert.MatchedCount != nil && envelope.Result["matched_count"] != float64(*tc.Assert.MatchedCount) {
				t.Errorf("matched_count=%v want %d", envelope.Result["matched_count"], *tc.Assert.MatchedCount)
			}
			if tc.Assert.CountComplete != nil && envelope.Result["count_complete"] != *tc.Assert.CountComplete {
				t.Errorf("count_complete=%v want %v", envelope.Result["count_complete"], *tc.Assert.CountComplete)
			}
			if tc.Assert.Identity != "" {
				parts := strings.SplitN(tc.Assert.Identity, "/", 2)
				if len(parts) != 2 {
					t.Errorf("invalid identity assertion %q", tc.Assert.Identity)
					return
				}
				if !containsResourceIdentity(envelope.Result, parts[0], parts[1]) {
					t.Errorf("identity %q absent from structured tool result", tc.Assert.Identity)
				}
			}
			for _, want := range tc.Assert.Contains {
				if !strings.Contains(result.Content, want) {
					t.Errorf("expected evidence %q absent: %s", want, result.Content)
				}
			}
		})
	}
}
