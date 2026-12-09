package investigation

import (
	"encoding/json"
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

func TestAgentPromptTreatsEvidenceAsUntrustedAndProhibitsUnsupportedClaims(t *testing.T) {
	prompt := agentSystemPrompt()
	for _, want := range []string{"untrusted", "shell", "exec", "Helm", "mutation", "approved NERV tool", "executed", "CPU", "OOMKilled", "exit code 137 alone is not proof", "capability gap", "get_cluster_health", "get_resource_utilization", "list_workloads", "matched_count", "count_complete", "Never invent", "zero result", "multiple tools", "coverage", "evidence_used", "optional future operator checks"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
}

func TestCandidateQualityRejectsPlanningAndMissingTools(t *testing.T) {
	planning := structuredAnswer{Answer: "I need to investigate the pod. Let me check its logs.", RecommendedAction: "Inspect logs."}
	if err := validateCandidateQuality(planning, []string{"list_workloads"}, true); err == nil {
		t.Fatal("planning answer accepted")
	}
	finding := structuredAnswer{Answer: "No current finding was established.", RecommendedAction: "Collect evidence."}
	if err := validateCandidateQuality(finding, nil, true); err == nil {
		t.Fatal("zero-tool candidate accepted")
	}
	if err := validateCandidateQuality(finding, nil, false); err != nil {
		t.Fatalf("capability-gap candidate rejected: %v", err)
	}
}

func TestSubstantiveFindingAllowsRoundedUnitsAndCombinesLiveEvidence(t *testing.T) {
	// Shapes are reduced from the 2026-12-09 DeepSeek run. Keep the original
	// nested result structure and exact ClickHouse sample value.
	rank := Evidence{
		Source: "tool.rank_resource_usage", Outcome: EvidencePartial,
		Summary: `{"ok":true,"result":{"kind":"workload","metric":"memory","complete":false,"items":[{"kind":"StatefulSet","namespace":"clickhouse","name":"ck-cluster-clickhouse-0-0","pod_count":1,"containers_measured":1,"memory_bytes":{"usage":3544215552,"request":4294967296,"limit":4294967296,"request_utilization_pct":82.52019882202148,"limit_utilization_pct":82.52019882202148,"missing_request_count":0,"missing_limit_count":0}}]}}`,
	}
	utilization := Evidence{
		Source: "tool.get_resource_utilization", Outcome: EvidencePartial,
		Summary: `{"ok":true,"result":{"pod_leaders":{"memory":{"kind":"Pod","namespace":"clickhouse","name":"ck-cluster-clickhouse-0-0-0","pod_count":1,"containers_measured":1,"memory_bytes":{"usage":3544215552,"request":4294967296,"limit":4294967296,"request_utilization_pct":82.52019882202148,"limit_utilization_pct":82.52019882202148,"missing_request_count":0,"missing_limit_count":0}}},"memory_limit_risk":{"eligible_containers":168,"measured_containers":162,"ranked_containers":60,"returned_count":5,"truncated":true,"items":[{"namespace":"clickhouse","workload_kind":"StatefulSet","workload":"ck-cluster-clickhouse-0-0","pod":"ck-cluster-clickhouse-0-0-0","container":"clickhouse-server","usage_bytes":3544215552,"limit_bytes":4294967296,"utilization_pct":82.52019882202148}]},"observed_at":"2026-12-09T17:35:02.689642052Z","complete":true,"metrics_available":true,"state":"data","metrics_pod_count":140,"selected_pod_count":146,"correlated_pod_count":140,"pods_without_metrics_count":6,"unmatched_metric_pod_count":0,"unmatched_metric_container_count":0,"invalid_usage_count":0,"matched_workload_count":103,"returned_count":13,"truncated":true}}`,
	}
	answer := structuredAnswer{
		Answer:     "ClickHouse Pod 'clickhouse/ck-cluster-clickhouse-0-0-0' used 3.3 GiB of memory, about 82.5% of its 4 GiB limit. The StatefulSet 'clickhouse/ck-cluster-clickhouse-0-0' ranking reports the same sample; coverage is incomplete.",
		Confidence: "medium", RecommendedAction: "Monitor the observed sample and review sustained trends before changing limits.",
	}
	tools := []string{"rank_resource_usage", "get_resource_utilization"}
	evidence := []Evidence{rank, utilization}
	if err := validateGroundedResourceReferences(answer.Answer, answer.RecommendedAction, evidence, nil); err != nil {
		t.Fatalf("live resource identities rejected: %v", err)
	}
	if err := validateSubstantiveFinding(answer, evidence, tools); err != nil {
		t.Fatalf("rounded, converted multi-tool finding rejected: %v", err)
	}
	if err := validateSubstantiveFinding(answer, evidence[:1], tools); err != nil {
		t.Fatalf("finding was incorrectly required to match one evidence item: %v", err)
	}
}

func TestSubstantiveFindingRequiresUsableEvidenceAndRejectsPlaceholders(t *testing.T) {
	evidence := []Evidence{{Source: "tool.list_workloads", Outcome: EvidenceSuccess, Summary: `{"ok":true,"result":{"phase":"Running"}}`}}
	short := structuredAnswer{Answer: "Running.", Confidence: "high", RecommendedAction: "Continue monitoring."}
	if err := validateSubstantiveFinding(short, evidence, []string{"list_workloads"}); err != nil {
		t.Fatalf("finding with usable evidence rejected: %v", err)
	}
	if err := validateSubstantiveFinding(short, nil, []string{"list_workloads"}); err == nil {
		t.Fatal("finding without retained evidence accepted")
	}
	for _, placeholder := range []string{"PARTIAL", "SUCCESS", "UNKNOWN"} {
		candidate := structuredAnswer{Answer: placeholder, RecommendedAction: "Review evidence."}
		if err := validateCandidateQuality(candidate, []string{"list_workloads"}, true); err == nil {
			t.Errorf("candidate quality accepted placeholder %q", placeholder)
		}
		if err := validateSubstantiveFinding(candidate, evidence, []string{"list_workloads"}); err == nil {
			t.Errorf("substantive finding accepted placeholder %q", placeholder)
		}
	}
}

func TestCapabilityGapFindingRequiresUnknownAndNoStateClaims(t *testing.T) {
	valid := structuredAnswer{Answer: "Metrics API is unavailable, so current utilization was not collected.", Confidence: "unknown", Uncertainty: []string{"Workload utilization could not be observed."}, RecommendedAction: "Restore Metrics API access.", EvidenceUsed: []string{SourceHTTPAsk}}
	if err := validateCapabilityGapFinding(valid); err != nil {
		t.Fatalf("valid gap rejected: %v", err)
	}
	for _, answer := range []structuredAnswer{
		{Answer: "The cluster is healthy.", Confidence: "unknown"},
		{Answer: "Metrics unavailable; 12 pods are running.", Confidence: "unknown"},
		{Answer: "Metrics unavailable.", Confidence: "high"},
	} {
		if err := validateCapabilityGapFinding(answer); err == nil {
			t.Errorf("unsupported capability-gap finding accepted: %+v", answer)
		}
	}
}

func TestHistoricalRestartCapabilityPreflightCoversIntervalParaphrases(t *testing.T) {
	for _, question := range []string{
		"Rank workloads by restart count over the last seven days.",
		"How many restarts happened in the past week?",
		"How many container restarts occurred during the last 7d?",
		"Compare restart counts between December 1 and December 8.",
		"What was the restart rate per hour over the last week?",
		"Did the restart counter increase between December 1 and December 8?",
		"Show historical restart-counter changes since December 1.",
		"How frequently did containers restart over the last week?",
	} {
		if !asksHistoricalRestartCount(question) {
			t.Errorf("historical restart interval not recognized: %q", question)
		}
	}
	if requiresHistoricalRestartCapabilityGap("Show restart history since December 1.", nil) {
		t.Fatal("historical inventory request was misclassified as a counter metric")
	}
	for _, question := range []string{
		"Which Pods are restarting now?",
		"Which workloads restarted in the last 10 minutes?",
		"Which workloads had repeated container restarts in the last 10 minutes, and what might cause them?",
		"Which Pods were restarting during the last hour, and why?",
		"How many container restarts occurred in the last 24 hours, and what is causing them?",
	} {
		if isStandaloneHistoricalRestartMetric(question) || requiresHistoricalRestartCapabilityGap(question, nil) {
			t.Errorf("recent or compound current-state investigation was diverted to historical capability gap: %q", question)
		}
	}
	if hasHistoricalRestartDataSource(nil) || !requiresHistoricalRestartCapabilityGap("How many restarts in the last 7d?", nil) {
		t.Fatal("missing historical source did not select deterministic capability gap")
	}
	historicalTool := []ToolDefinition{{Function: ToolFunction{Name: "query_metrics", Description: "Read historical restart counter time-series deltas by interval."}}}
	if !hasHistoricalRestartDataSource(historicalTool) || requiresHistoricalRestartCapabilityGap("How many restarts in the last 7d?", historicalTool) {
		t.Fatal("historical restart-capable tool was not detected")
	}
	gap := historicalRestartCapabilityFinding()
	if gap.Confidence != "unknown" || gap.Budget.Outcome != "capability_unavailable" || gap.Budget.StopReason != "historical_restart_data_unavailable" || len(gap.ToolsUsed) != 0 || !strings.Contains(gap.Answer, "cumulative") || !strings.Contains(gap.Answer, "latest termination") {
		t.Fatalf("invalid deterministic capability gap: %+v", gap)
	}
}

func TestRestartAbsenceRequiresCompleteExecutedScopeAndAllowsClusterWideFilter(t *testing.T) {
	request := Request{Question: "Which workloads had repeated container restarts?"}
	args := json.RawMessage(`{"namespace":"","kind":"pod","label_selector":"","name_contains":"","pod_status":"restarting","min_restarts":2,"restart_window_seconds":600}`)
	complete := Evidence{Source: "tool.list_workloads", Outcome: EvidenceSuccess, ToolArguments: args, Summary: `{"ok":true,"result":{"matched_count":0,"returned_count":0,"count_complete":true,"items":[]}}`}
	valid := "No workloads were observed across the cluster using the cluster-wide repeated-restart filter."
	if !hasUnrestrictedRestartAbsence(valid) || !restartAbsenceIsScoped(valid, restartQueryScope{}) {
		t.Fatal("valid cluster-wide filtered absence rejected")
	}
	if err := validateEvidenceAdequacy(request, structuredAnswer{Answer: valid}, []Evidence{complete}); err != nil {
		t.Fatalf("complete cluster-wide filtered absence rejected: %v", err)
	}
	if err := validateEvidenceAdequacy(request, structuredAnswer{Answer: "No Pods matched the cluster-wide repeated-restart filter."}, []Evidence{complete}); err != nil {
		t.Fatalf("direct cluster-wide zero-match statement rejected: %v", err)
	}
	narrow := complete
	narrow.ToolArguments = json.RawMessage(`{"namespace":"apps","kind":"pod","label_selector":"app=clickhouse","name_contains":"ck-cluster","pod_status":"restarting","min_restarts":3,"restart_window_seconds":300}`)
	scope, found := completeZeroRestartQuery([]Evidence{narrow})
	if !found || scope != (restartQueryScope{Namespace: "apps", LabelSelector: "app=clickhouse", NameContains: "ck-cluster", MinRestarts: 3, RestartWindowSeconds: 300}) {
		t.Fatalf("executed restart scope not preserved: scope=%+v found=%v", scope, found)
	}
	if err := validateEvidenceAdequacy(request, structuredAnswer{Answer: "No Pods matched this exact filter in namespace apps."}, []Evidence{narrow}); err != nil {
		t.Fatalf("absence within exact namespace/selector/name filter rejected: %v", err)
	}
	for _, tc := range []struct {
		name     string
		evidence Evidence
		answer   string
	}{
		{"unqualified absence", complete, "No workloads were observed."},
		{"unqualified absence without auxiliary verb", complete, "No workloads observed."},
		{"filtered result followed by unrestricted absence", complete, "No Pods matched this exact filter; no workloads were observed across the cluster."},
		{"wrong outcome", Evidence{Source: complete.Source, Outcome: EvidenceExecutionError, ToolArguments: args, Summary: complete.Summary}, valid},
		{"missing arguments", Evidence{Source: complete.Source, Outcome: EvidenceSuccess, Summary: complete.Summary}, valid},
		{"missing label selector argument", Evidence{Source: complete.Source, Outcome: EvidenceSuccess, ToolArguments: json.RawMessage(`{"namespace":"","kind":"pod","name_contains":"","pod_status":"restarting","min_restarts":2,"restart_window_seconds":600}`), Summary: complete.Summary}, valid},
		{"invalid threshold", Evidence{Source: complete.Source, Outcome: EvidenceSuccess, ToolArguments: json.RawMessage(`{"namespace":"","kind":"pod","label_selector":"","name_contains":"","pod_status":"restarting","min_restarts":0,"restart_window_seconds":600}`), Summary: complete.Summary}, valid},
		{"invalid window", Evidence{Source: complete.Source, Outcome: EvidenceSuccess, ToolArguments: json.RawMessage(`{"namespace":"","kind":"pod","label_selector":"","name_contains":"","pod_status":"restarting","min_restarts":2,"restart_window_seconds":0}`), Summary: complete.Summary}, valid},
		{"namespace claim differs from executed scope", Evidence{Source: complete.Source, Outcome: EvidenceSuccess, ToolArguments: json.RawMessage(`{"namespace":"apps","kind":"pod","label_selector":"","name_contains":"","pod_status":"restarting","min_restarts":2,"restart_window_seconds":600}`), Summary: complete.Summary}, "No Pods matched this filter in namespace monitoring."},
		{"missing matched count", Evidence{Source: complete.Source, Outcome: EvidenceSuccess, ToolArguments: args, Summary: `{"ok":true,"result":{"count_complete":true,"items":[]}}`}, valid},
		{"incomplete count", Evidence{Source: complete.Source, Outcome: EvidenceSuccess, ToolArguments: args, Summary: `{"ok":true,"result":{"matched_count":0,"count_complete":false,"items":[]}}`}, valid},
		{"cluster-wide claim from namespace scope", Evidence{Source: complete.Source, Outcome: EvidenceSuccess, ToolArguments: json.RawMessage(`{"namespace":"apps","kind":"pod","label_selector":"","name_contains":"","pod_status":"restarting","min_restarts":2,"restart_window_seconds":600}`), Summary: complete.Summary}, valid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateEvidenceAdequacy(request, structuredAnswer{Answer: tc.answer}, []Evidence{tc.evidence}); err == nil {
				t.Fatal("unsupported restart absence claim accepted")
			}
		})
	}
}

func TestRestartEvidenceDistinguishesCumulativeCountFromIntervalCounts(t *testing.T) {
	req := Request{Question: "Which Pods are repeatedly restarting?"}
	evidence := []Evidence{{
		Source: "tool.list_workloads", Outcome: EvidenceSuccess,
		ToolArguments: json.RawMessage(`{"pod_status":"restarting","min_restarts":2,"restart_window_seconds":600}`),
		Summary:       `{"ok":true,"result":{"matched_count":1,"count_complete":true,"items":[{"restartCount":4,"lastTermination":{"finishedAt":"2026-12-09T10:00:00Z"}}]}}`,
	}}
	intervalClaim := structuredAnswer{Answer: "The Pod had 4 restarts in the last 10 minutes.", Confidence: "high", RecommendedAction: "No action."}
	if err := validateEvidenceAdequacy(req, intervalClaim, evidence); err == nil {
		t.Fatal("cumulative restartCount was treated as interval restart count")
	}
	qualified := intervalClaim
	qualified.Answer = "The Pod has cumulative restartCount 4; its latest termination was observed at the returned timestamp."
	if err := validateEvidenceAdequacy(req, qualified, evidence); err != nil {
		t.Fatalf("qualified cumulative count and latest observation rejected: %v", err)
	}
}

func TestEvidenceAdequacyRequiresRelevantMetricsAndHistoricalGaps(t *testing.T) {
	question := Request{Question: "Which workloads are at risk of exceeding their memory limit?"}
	answer := structuredAnswer{Answer: "Memory risk is high.", Confidence: "high", RecommendedAction: "Scale workloads."}
	unrelated := []Evidence{{Source: "tool.get_cluster_health", Outcome: EvidenceSuccess, Summary: `{"ok":true,"result":{"status":"healthy"}}`}}
	if err := validateEvidenceAdequacy(question, answer, unrelated); err == nil {
		t.Fatal("unrelated cluster-health evidence accepted for memory-limit risk")
	}
	gap := structuredAnswer{Answer: "Memory utilization could not be collected because Metrics API is unavailable.", Confidence: "unknown", Uncertainty: []string{"Current risk cannot be determined."}, RecommendedAction: "Restore Metrics API access."}
	if err := validateEvidenceAdequacy(question, gap, []Evidence{{Source: "tool.get_resource_utilization", Outcome: EvidenceUnavailable, Summary: `{"ok":false,"error":"Metrics API unavailable"}`}}); err != nil {
		t.Fatalf("observed metrics capability gap rejected: %v", err)
	}
	gapWithoutUncertainty := gap
	gapWithoutUncertainty.Uncertainty = nil
	if err := validateEvidenceAdequacy(question, gapWithoutUncertainty, []Evidence{{Source: "tool.get_resource_utilization", Outcome: EvidenceUnavailable, Summary: `{"ok":false,"error":"Metrics API unavailable"}`}}); err == nil {
		t.Fatal("memory capability gap without uncertainty accepted")
	}
	if err := validateEvidenceAdequacy(question, gap, nil); err == nil {
		t.Fatal("unverified Metrics API failure claim accepted")
	}

	historical := Request{Question: "Rank workloads by restart count over the last seven days."}
	finding := structuredAnswer{Answer: "No workload had repeated restarts.", Confidence: "high", RecommendedAction: "No action."}
	if err := validateEvidenceAdequacy(historical, finding, []Evidence{{Source: "tool.list_warning_events", Outcome: EvidenceSuccess, Summary: `{"ok":true,"result":[]}`}}); err == nil {
		t.Fatal("historical restart claim accepted from warning events")
	}
	gap.Answer = "A seven-day restart ranking cannot be determined from current snapshots; historical counter changes are not available."
	if err := validateEvidenceAdequacy(historical, gap, unrelated); err != nil {
		t.Fatalf("qualified historical capability gap rejected: %v", err)
	}
	gap.Uncertainty = nil
	if err := validateEvidenceAdequacy(historical, gap, unrelated); err == nil {
		t.Fatal("historical capability gap without uncertainty accepted")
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

func TestEvidenceReferencesMustUseExecutedEvidence(t *testing.T) {
	if err := validateEvidenceReferences([]string{SourceHTTPAsk}, []string{"list_workloads"}, SourceHTTPAsk); err == nil {
		t.Fatal("trigger-only citation accepted despite executed tools")
	}
	if err := validateEvidenceReferences([]string{"list_workloads"}, []string{"list_workloads"}, SourceHTTPAsk); err != nil {
		t.Fatal(err)
	}
	if err := validateEvidenceReferences([]string{"tool.list_workloads"}, []string{"list_workloads"}, SourceHTTPAsk); err != nil {
		t.Fatal(err)
	}
	if err := validateEvidenceReferences([]string{"get_cluster_health"}, []string{"list_workloads"}, SourceHTTPAsk); err == nil {
		t.Fatal("unexecuted tool reference accepted")
	}
	if err := validateEvidenceReferences(nil, []string{"list_workloads"}, SourceHTTPAsk); err == nil {
		t.Fatal("missing tool evidence reference accepted")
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

func TestAdvisoryMetadataIsServerOwned(t *testing.T) {
	for _, content := range []string{
		`{"answer":"Check the reported volume ownership.","uncertainty":[],"recommended_action":"Compare effective UID and directory ownership."}`,
		`{"answer":"Check the reported volume ownership.","uncertainty":[],"recommended_action":"Compare effective UID and directory ownership.","confidence":"high","evidence_used":["operator trigger"]}`,
		`{"answer":"Check the reported volume ownership.","uncertainty":[],"recommended_action":"Compare effective UID and directory ownership.","confidence":"high","evidence_used":["get_pod_logs"]}`,
	} {
		got, err := parseFinding(content, true)
		if err != nil || got.Confidence != "unknown" || len(got.EvidenceUsed) != 0 {
			t.Fatalf("advice depends on model-generated provenance: %+v err=%v", got, err)
		}
	}
	for _, content := range []string{
		`{"answer":"Unfinished JSON`,
		`{"answer":"","uncertainty":[],"recommended_action":"Check ownership."}`,
		`{"answer":"Check ownership.","uncertainty":[],"recommended_action":""}`,
		`{"answer":"Check ownership.","uncertainty":[],"recommended_action":"Check UID.","unexpected":true}`,
	} {
		if _, err := parseFinding(content, true); err == nil {
			t.Fatalf("malformed advisory accepted: %s", content)
		}
	}
	format := finalResponseFormat()["json_schema"].(map[string]any)["schema"].(map[string]any)
	properties := format["properties"].(map[string]any)
	if len(properties) != 4 || properties["confidence"] == nil || properties["evidence_used"] != nil {
		t.Fatalf("live finding schema must use server-owned provenance: %+v", properties)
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
