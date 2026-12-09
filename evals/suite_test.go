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
func TestIssue85ControlsAreVersionedVerbatim(t *testing.T) {
	suite, err := LoadSuite()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"cluster-health":                 "How is the cluster doing?",
		"warning-events":                 "What can you tell me about the warning events?",
		"clickhouse-warning-advice":      "What should I do about ClickHouse warnings involving a mismatch between the process user and data directory owner, disabled rseq, and disabled Linux delay accounting?",
		"pod-resource-leaders":           "What's the pod that is using the most resources?",
		"signoz-pod-count":               "How many pods are running in the signoz namespace?",
		"repeated-restart-investigation": "Are there any workloads experiencing repeated container restarts, and what might be causing them?",
		"missing-resource-config":        "Which workloads are missing CPU or memory requests and limits?",
		"top-five-memory":                "What are the top 5 pods consuming the most memory across the cluster?",
		"failing-helmrelease":            "Are there any HelmReleases that are not ready?",
		"not-ready-pods":                 "Are there any pods that are not ready, and what is preventing them from becoming ready?",
		"warning-workload-correlation":   "Are there any warning events that correlate with currently unhealthy workloads?",
		"approaching-memory-limits":      "Are any workloads approaching their configured memory limits?",
		"highest-restarts-seven-days":    "Which workloads have experienced the highest number of restarts over the past seven days?",
		"missing-target":                 "Why is the deployment nerv-control-test in the nerv namespace failing?",
	}
	if len(suite.ControlQuestions) != len(want) {
		t.Fatalf("control count=%d want %d", len(suite.ControlQuestions), len(want))
	}
	controls := make(map[string]string, len(suite.ControlQuestions))
	for _, control := range suite.ControlQuestions {
		if _, duplicate := controls[control.ID]; duplicate {
			t.Errorf("duplicate control id %q", control.ID)
		}
		controls[control.ID] = control.Question
	}
	for id, question := range want {
		if got := controls[id]; got != question {
			t.Errorf("control %q question=%q want %q", id, got, question)
		}
		found := false
		for _, scenario := range suite.Questions {
			if scenario.ControlID == id && scenario.Question == question {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("control %q has no exact scenario", id)
		}
	}
}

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
			if tc.TypedIntent != "" {
				classification := investigation.QueryClassification{
					Intent: tc.TypedIntent, Recognized: true,
					Arguments: investigation.QueryArguments{
						Namespace: stringArgument(tc.Arguments, "namespace"), NameContains: stringArgument(tc.Arguments, "name_contains"),
						LabelSelector: stringArgument(tc.Arguments, "label_selector"), Resource: tc.TypedResource,
					},
				}
				_, generation, outcome, ok := investigation.ExecuteTypedQuery(context.Background(), investigation.Request{Question: tc.Question, Source: investigation.SourceHTTPAsk}, classification, client, 8192)
				if !ok || outcome != "recognized" {
					t.Fatalf("production typed query path did not execute: ok=%v outcome=%s", ok, outcome)
				}
				if generation.Budget.ExecutionMode != "typed_query" || generation.Budget.ClassificationCalls != 1 || generation.Budget.ToolCallsUsed != 1 || generation.Budget.RoundsUsed != 0 || generation.Budget.QualityReviews != 0 {
					t.Fatalf("unexpected typed query budget: %+v", generation.Budget)
				}
				answer := strings.ToLower(generation.Answer)
				if tc.Assert.Identity != "" && !strings.Contains(answer, strings.ToLower(tc.Assert.Identity)) {
					t.Fatalf("typed answer missing identity %q: %s", tc.Assert.Identity, generation.Answer)
				}
				if tc.Assert.MustMentionPartial && !strings.Contains(answer, "observed leaders, not guaranteed global maxima") {
					t.Fatalf("typed answer did not disclose incomplete coverage: %s", generation.Answer)
				}
				return
			}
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

func stringArgument(arguments map[string]any, key string) string {
	value, _ := arguments[key].(string)
	return value
}
