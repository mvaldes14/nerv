package investigation

import (
	"encoding/json"
	"testing"
)

// These qualification regressions are added before the fixes. Each test must
// fail on the pre-stabilization implementation and pass once the contract is
// enforced.
func TestQualificationWarningCorrelationDoesNotUseInventoryQuery(t *testing.T) {
	req := Request{
		Source:   SourceHTTPAsk,
		Question: "Which retained warnings correlate with workloads that are currently unhealthy?",
	}
	classification := QueryClassification{
		Intent: QueryIntentWarningEvents, Recognized: true,
	}
	_, _, outcome, ok := prepareTypedQuery(req, classification, true, 8192)
	if ok || outcome == "recognized" {
		t.Fatalf("warning inventory incorrectly satisfies correlation request: outcome=%q ok=%v", outcome, ok)
	}
}

func TestQualificationMemoryRiskRejectsPlaceholderAnswer(t *testing.T) {
	answer := structuredAnswer{
		Answer: "PARTIAL", Confidence: "high",
		RecommendedAction: "Review the returned observations.",
	}
	if err := validateCandidateQuality(answer, []string{"get_resource_utilization"}, true); err == nil {
		t.Fatal("placeholder-only memory-risk finding accepted")
	}
}

func TestQualificationFilteredZeroRestartResultCannotClaimNoWorkloads(t *testing.T) {
	req := Request{Question: "Which workloads had repeated container restarts, and what may be causing them?"}
	answer := structuredAnswer{
		Answer: "No workloads were observed.", Confidence: "high",
		RecommendedAction: "No action is needed.",
	}
	evidence := []Evidence{{
		Source: "tool.list_workloads", Outcome: EvidenceSuccess,
		ToolArguments: json.RawMessage(`{"namespace":"","kind":"pod","pod_status":"restarting","min_restarts":2,"restart_window_seconds":600}`),
		Summary:       `{"ok":true,"result":{"matched_count":0,"returned_count":0,"count_complete":true,"items":[]}}`,
	}}
	if err := validateEvidenceAdequacy(req, answer, evidence); err == nil {
		t.Fatal("filtered zero-match restart scan accepted as unrestricted workload absence")
	}
}

func TestQualificationFindingRejectsNonexistentNERVToolRecommendation(t *testing.T) {
	answer := structuredAnswer{
		Answer:            "Seven-day restart counts are unavailable from current cluster state.",
		Confidence:        "unknown",
		Uncertainty:       []string{"No historical counter data was collected."},
		RecommendedAction: "Run get_pods_detailed_with_history for the requested interval.",
	}
	definitions := []ToolDefinition{{Function: ToolFunction{Name: "get_cluster_health"}}, {Function: ToolFunction{Name: "list_workloads"}}}
	if err := validateNERVToolRecommendations(answer, definitions); err == nil {
		t.Fatal("recommendation to nonexistent NERV tool accepted")
	}
}
