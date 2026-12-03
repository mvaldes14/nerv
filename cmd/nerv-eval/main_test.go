package main

import (
	"testing"

	"github.com/mvaldes14/nerv/internal/investigation"
)

func TestEvaluateScenarioRequiresExpectedGroundedTool(t *testing.T) {
	item := scenario{ID: "health", ExpectedTools: []string{"get_cluster_health"}, MinimumToolCalls: 1, MinimumNodeCount: 1}
	finding := investigation.Finding{
		ID:        "incident-1",
		Answer:    "All observed nodes are Ready.",
		ToolsUsed: []string{"get_cluster_health"},
		Evidence:  []investigation.Evidence{{Source: "tool.get_cluster_health", Summary: `{"ok":true,"result":{"nodes":{"total":6}}}`}},
		Budget:    investigation.BudgetMetadata{ToolCallsUsed: 1},
	}
	result := evaluate(item, finding, nil)
	if !result.Passed || len(result.Failures) != 0 {
		t.Fatalf("unexpected evaluation: %#v", result)
	}
}

func TestEvaluateScenarioRejectsTruncatedOrUngroundedResult(t *testing.T) {
	item := scenario{ID: "health", ExpectedTools: []string{"get_cluster_health"}, MinimumToolCalls: 1}
	finding := investigation.Finding{
		ID:     "incident-1",
		Answer: "Developing issues:",
		Budget: investigation.BudgetMetadata{ToolCallsUsed: 0, OutputTruncations: 1, StopReason: "model_output_limit"},
	}
	result := evaluate(item, finding, nil)
	if result.Passed || len(result.Failures) < 4 {
		t.Fatalf("unexpected evaluation: %#v", result)
	}
}
