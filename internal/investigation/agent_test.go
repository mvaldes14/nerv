package investigation

import (
	"fmt"
	"strings"
	"testing"
)

func TestStructuredAnswerValidation(t *testing.T) {
	answer, err := parseStructuredAnswer(`{"answer":"Vault is running.","confidence":"high","uncertainty":[],"recommended_action":"No action.","evidence_used":["list_workloads"]}`)
	if err != nil {
		t.Fatal(err)
	}
	if answer.Confidence != "high" || answer.RecommendedAction != "No action." {
		t.Fatalf("unexpected answer: %#v", answer)
	}
	for _, input := range []string{
		`not json`,
		`{"answer":"Unfinished JSON`,
		`{"answer":"Complete finding.","confidence":"high","uncertainty":[],"recommended_action":" ","evidence_used":[]}`,
		`{"answer":"x","confidence":"certain","uncertainty":[],"recommended_action":"x","evidence_used":[]}`,
		`{"answer":"x","confidence":"high","uncertainty":[],"recommended_action":"x","evidence_used":[],"extra":true}`,
		`{"answer":"","confidence":"high","uncertainty":[],"recommended_action":"Inspect evidence.","evidence_used":[]}`,
		`{"answer":"Risk replacement �","confidence":"low","uncertainty":[],"recommended_action":"Inspect."}`,
		`{"answer":"Finding","confidence":"low","uncertainty":["uncertain �"],"recommended_action":"Inspect."}`,
	} {
		if _, err := parseStructuredAnswer(input); err == nil {
			t.Fatalf("invalid answer accepted: %s", input)
		}
	}
}

func TestAgentPromptDefinesGenericEvidenceAndSecurityRules(t *testing.T) {
	prompt := agentSystemPrompt()
	for _, want := range []string{"read-only", "untrusted", "supplied tools", "unexecuted action", "Ground claims", "completeness", "Zero proves absence", "Never invent", "distinct gap", "smallest useful scope", "stop when it sufficiently answers", "complete count", "uncertainty (array)", "No surrounding prose", "unavailable evidence", "budget permits", "When a tool fails", "revised arguments", "capability discovery", "alternative evidence sources", "Avoid repeating identical failed calls", "budget permits", "report remaining limitations", "evidence_used", "human approval", "Respect resource types", "never infer a type", "Node metrics are node-level"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
	for _, unwanted := range []string{"get_cluster_health", "get_resource_utilization", "list_workloads", "restart_window_seconds", "seven days"} {
		if strings.Contains(prompt, unwanted) {
			t.Errorf("prompt contains question-specific instruction %q", unwanted)
		}
	}
}

func TestEvidenceIntegrityRequiresUsableEvidenceForSuccessfulTools(t *testing.T) {
	if err := validateEvidenceIntegrity(nil, nil); err != nil {
		t.Fatalf("tool-free answer rejected: %v", err)
	}
	if err := validateEvidenceIntegrity(nil, []string{"list_workloads"}); err == nil {
		t.Fatal("successful tool claim accepted without retained evidence")
	}
	evidence := []Evidence{{Source: "tool.list_workloads", Outcome: EvidenceSuccess, Summary: `{"ok":true,"result":{"phase":"Running"}}`}}
	if err := validateEvidenceIntegrity(evidence, []string{"list_workloads"}); err != nil {
		t.Fatalf("matching usable evidence rejected: %v", err)
	}
	if err := validateEvidenceIntegrity(evidence, []string{"get_cluster_health"}); err == nil {
		t.Fatal("unrelated evidence accepted for successful tool")
	}
}

func TestCapabilityGapFindingRequiresUnknownConfidenceAndLimitation(t *testing.T) {
	valid := structuredAnswer{Answer: "Metrics API is unavailable, so current utilization was not collected.", Confidence: "unknown", Uncertainty: []string{"Workload utilization could not be observed."}, RecommendedAction: "Restore Metrics API access.", EvidenceUsed: []string{SourceHTTPAsk}}
	if err := validateCapabilityGapFinding(valid); err != nil {
		t.Fatalf("valid gap rejected: %v", err)
	}
	for _, answer := range []structuredAnswer{
		{Answer: "The cluster is healthy.", Confidence: "unknown"},
		{Answer: "Metrics unavailable.", Confidence: "high"},
	} {
		if err := validateCapabilityGapFinding(answer); err == nil {
			t.Errorf("unsupported capability-gap finding accepted: %+v", answer)
		}
	}
}

func TestEvidenceFailureClassification(t *testing.T) {
	cases := map[string]EvidenceOutcome{
		"forbidden by API":              EvidenceForbidden,
		"HTTP status 404":               EvidenceUnavailable,
		"user not found in local cache": EvidenceExecutionError,
		"invalid namespace":             EvidenceInvalidArguments,
		"upstream unavailable":          EvidenceUnavailable,
		"transport broke":               EvidenceExecutionError,
	}
	for message, want := range cases {
		if got := classifyEvidenceFailure(fmt.Errorf("%s", message)); got != want {
			t.Errorf("classify(%q)=%q, want %q", message, got, want)
		}
	}
}

func TestInferToolOutcomeDetectsPartialAndFailurePayloads(t *testing.T) {
	cases := []struct {
		content string
		want    EvidenceOutcome
	}{
		{`{"ok":true,"result":{"items":[],"count_complete":true}}`, EvidenceSuccess},
		{`{"ok":true,"result":{"items":[{}],"truncated":true}}`, EvidencePartial},
		{`{"ok":true,"result":{"count_complete":false}}`, EvidencePartial},
		{`{"ok":false,"error_class":"unavailable"}`, EvidenceExecutionError},
		{`malformed`, EvidenceExecutionError},
	}
	for _, tc := range cases {
		if got := inferToolOutcome(ToolResult{Content: tc.content}); got != tc.want {
			t.Errorf("inferToolOutcome(%s)=%q, want %q", tc.content, got, tc.want)
		}
	}
}

func TestGroundedResourceReferencesRejectUnobservedNames(t *testing.T) {
	evidence := []Evidence{{Source: "tool.list_workloads", Summary: `{"ok":true,"result":{"items":[{"resource":{"namespace":"nerv","name":"nerv-abc"}}]}}`}}
	if err := validateGroundedResourceReferences("`nerv/nerv-abc` is running.", "Continue monitoring `nerv/nerv-abc`.", evidence, nil); err != nil {
		t.Fatal(err)
	}
	if err := validateGroundedResourceReferences("`monitoring/prometheus-operator` is failing.", "Restart it.", evidence, nil); err == nil {
		t.Fatal("unobserved resource accepted")
	}
	if err := validateGroundedResourceReferences("The `apps/v1` Deployment is healthy.", "No action.", evidence, nil); err != nil {
		t.Fatalf("API version treated as resource: %v", err)
	}
	if err := validateGroundedResourceReferences("`apps/api` is targeted.", "Inspect `apps/api`.", nil, &Target{Namespace: "apps", Name: "api"}); err != nil {
		t.Fatalf("explicit target rejected: %v", err)
	}
}

func TestFinishReasonTruncationDetection(t *testing.T) {
	for _, reason := range []string{"length", "max_tokens", "max_output_tokens"} {
		if !finishReasonTruncated(reason) {
			t.Errorf("finish reason %q not detected", reason)
		}
	}
	if finishReasonTruncated("stop") {
		t.Fatal("stop finish reason detected as truncation")
	}
}

func TestBoundedToolContentLimitsPersistedEvidence(t *testing.T) {
	content, used := boundedToolContent(strings.Repeat("x", 1024), 256)
	if used > 256 || len(content) > 256 {
		t.Fatalf("content bytes=%d used=%d, want <=256", len(content), used)
	}
	if !strings.Contains(content, "truncated") {
		t.Fatalf("content does not report truncation: %s", content)
	}
	content, used = boundedToolContent("payload", 0)
	if used != 0 || !strings.Contains(content, "evidence byte limit") {
		t.Fatalf("content=%q used=%d", content, used)
	}
}

func TestValidateToolCallEnvelopeRejectsUnsafeAndDuplicateEnvelopes(t *testing.T) {
	seenIDs := map[string]bool{}
	seenCalls := map[string]bool{}
	valid := ToolCall{ID: "call-1", Type: "function", Function: ToolCallFunction{Name: "list_workloads", Arguments: `{}`}}
	if got := validateToolCallEnvelope(valid, seenIDs, seenCalls); got != "" {
		t.Fatalf("valid call rejected: %s", got)
	}
	if got := validateToolCallEnvelope(valid, seenIDs, seenCalls); !strings.Contains(got, "duplicate tool call ID") {
		t.Fatalf("duplicate ID result = %q", got)
	}
	badType := ToolCall{ID: "call-2", Type: "computer", Function: ToolCallFunction{Name: "list_workloads", Arguments: `{}`}}
	if got := validateToolCallEnvelope(badType, seenIDs, seenCalls); !strings.Contains(got, "unsupported tool call type") {
		t.Fatalf("bad type result = %q", got)
	}
	duplicate := ToolCall{ID: "call-3", Type: "function", Function: valid.Function}
	if got := validateToolCallEnvelope(duplicate, seenIDs, seenCalls); !strings.Contains(got, "duplicate tool call") {
		t.Fatalf("duplicate call result = %q", got)
	}
}

func TestValidateRequestBoundsModelControlledContext(t *testing.T) {
	if err := validateRequest(Request{Question: strings.Repeat("q", 4001)}); err == nil {
		t.Fatal("oversized question accepted")
	}
	if err := validateRequest(Request{Question: "check", Target: &Target{Name: strings.Repeat("n", 254)}}); err == nil {
		t.Fatal("oversized target accepted")
	}
	if err := validateRequest(Request{Question: "check", Target: &Target{Name: "pod"}}); err != nil {
		t.Fatalf("valid request rejected: %v", err)
	}
}

func TestOperatorQuestionsDoNotNotify(t *testing.T) {
	for _, source := range []string{SourceHTTPAsk, SourceCLI} {
		if shouldNotifySource(source) {
			t.Errorf("operator source %q should not notify", source)
		}
	}
	for _, source := range []string{SourceHTTPAlert, SourceKubernetesDetector} {
		if !shouldNotifySource(source) {
			t.Errorf("event source %q should notify", source)
		}
	}
}

func TestCostAccountingUnknownWithoutPrices(t *testing.T) {
	cost, status := calculateCost(AgentBudget{}, 100, 50)
	if cost != nil || status != "unknown_disabled" {
		t.Fatalf("cost=%v status=%s", cost, status)
	}
}

func TestStructuredAnswerDoesNotInferTruncationFromPunctuation(t *testing.T) {
	for _, content := range []string{
		`{"answer":"The supplied ownership warning warrants verification; disabled rseq affects profiling efficiency; delay accounting affects I/O wait metrics;","confidence":"unknown","uncertainty":["Live state not verified."],"recommended_action":"Check the actual process UID and volume owner.","evidence_used":["http.ask"]}`,
		`{"answer":"Verify the ownership mismatch before changing the volume.","confidence":"unknown","uncertainty":["Live state not verified."],"recommended_action":"Example read-only shell check: id;","evidence_used":["http.ask"]}`,
	} {
		if _, err := parseStructuredAnswer(content); err != nil {
			t.Fatalf("valid structured response rejected based on punctuation: %v", err)
		}
	}
}

func TestUnifiedFindingSchemaForToolFreeAnswer(t *testing.T) {
	content := `{"answer":"Based on supplied observation, ownership mismatch may prevent writes; current state was not verified.","confidence":"unknown","uncertainty":["No live evidence was collected."],"recommended_action":"Check effective UID and directory ownership before changing permissions.","evidence_used":["operator trigger"]}`
	got, err := parseFinding(content)
	if err != nil || got.Confidence != "unknown" {
		t.Fatalf("tool-free answer rejected: %+v err=%v", got, err)
	}
	format := finalResponseFormat()["json_schema"].(map[string]any)["schema"].(map[string]any)
	properties := format["properties"].(map[string]any)
	if len(properties) != 4 || properties["confidence"] == nil || properties["evidence_used"] != nil {
		t.Fatalf("finding schema must keep provenance server-owned: %+v", properties)
	}
}

func TestUsablePartialEvidenceRejectsFailedOrMissingPayloads(t *testing.T) {
	for _, content := range []string{
		`{"ok":false,"result":{"matched_count":137}}`,
		`{"ok":true,"truncated":true,"result":{"matched_count":137}}`,
		`{"ok":true,"truncated":true}`,
		`{"ok":true,"result":null}`,
		`{"ok":true}`,
		`{"ok":true,"preview":"sample"}`,
		`not JSON`,
	} {
		if usableAgentEvidence(EvidencePartial, content) {
			t.Fatalf("invalid partial evidence accepted: %s", content)
		}
	}
	if !usableAgentEvidence(EvidencePartial, `{"ok":true,"result":{"matched_count":137,"returned_count":38,"truncated":true}}`) {
		t.Fatal("valid bounded structured result rejected")
	}
}
