package investigation

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

type recordingQueryLLM struct {
	requests []AgentRequest
	response AgentResponse
}

type recordingTypedQueryTools struct {
	result ToolResult
	calls  []ToolCall
}

func (t *recordingTypedQueryTools) Definitions() []ToolDefinition { return nil }
func (t *recordingTypedQueryTools) Execute(_ context.Context, call ToolCall) ToolResult {
	t.calls = append(t.calls, call)
	result := t.result
	if result.Name == "" {
		result.Name = call.Function.Name
	}
	return result
}

func (l *recordingQueryLLM) Complete(_ context.Context, request AgentRequest) (AgentResponse, error) {
	l.requests = append(l.requests, request)
	return l.response, nil
}

func TestLLMQueryClassifierUsesOneStructuredCall(t *testing.T) {
	llm := &recordingQueryLLM{response: AgentResponse{
		Message:  AgentMessage{Content: `{"intent":"pod_count","arguments":{"namespace":"apps","name_contains":"api","label_selector":"","pod_state":"ready","workload_kind":"","flux_kind":""},"recognized":true,"ambiguous":false}`},
		Provider: "agentgateway", Model: "test-model", ResponseID: "response-1", Usage: TokenUsage{InputTokens: 20, OutputTokens: 10, TotalTokens: 30},
	}}
	classification, err := newLLMQueryClassifier(llm).Classify(context.Background(), Request{Question: "How many api pods are ready in apps?", Source: SourceHTTPAsk})
	if err != nil {
		t.Fatal(err)
	}
	if len(llm.requests) != 1 {
		t.Fatalf("classification calls=%d", len(llm.requests))
	}
	request := llm.requests[0]
	if request.ResponseFormat == nil || request.MaxOutputTokens != 500 || len(request.Tools) != 0 {
		t.Fatalf("classification request is not bounded structured output: %+v", request)
	}
	if classification.Intent != QueryIntentPodCount || classification.Arguments.PodState != "ready" || classification.RequestID != "response-1" || classification.Usage.TotalTokens != 30 {
		t.Fatalf("unexpected classification: %+v", classification)
	}
}

func TestNormalizeQueryClassificationRejectsAmbiguousAndScopeWidening(t *testing.T) {
	tests := []struct {
		name           string
		req            Request
		classification QueryClassification
	}{
		{
			name: "ambiguous",
			req:  Request{Source: SourceHTTPAsk},
			classification: QueryClassification{Intent: QueryIntentPodCount, Recognized: true, Ambiguous: true,
				Arguments: QueryArguments{PodState: "all"}},
		},
		{
			name: "target namespace conflict",
			req:  Request{Source: SourceHTTPAsk, Target: &Target{Namespace: "payments"}},
			classification: QueryClassification{Intent: QueryIntentPodCount, Recognized: true,
				Arguments: QueryArguments{Namespace: "default", PodState: "all"}},
		},
		{
			name: "scoped cluster health",
			req:  Request{Source: SourceHTTPAsk},
			classification: QueryClassification{Intent: QueryIntentClusterHealth, Recognized: true,
				Arguments: QueryArguments{Namespace: "apps"}},
		},
		{
			name: "unsupported source",
			req:  Request{Source: SourceHTTPAlert},
			classification: QueryClassification{Intent: QueryIntentPodCount, Recognized: true,
				Arguments: QueryArguments{PodState: "all"}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := normalizeQueryClassification(test.req, test.classification); err == nil {
				t.Fatal("expected classification rejection")
			}
		})
	}
}

func TestTypedEligibilityRequiresEntireRequestAndPreservesSimpleParaphrases(t *testing.T) {
	for _, tc := range []struct {
		name, question, intent string
		want                   bool
	}{
		{"warning correlation", "Which warning events are associated with currently unhealthy workloads?", QueryIntentWarningEvents, false},
		{"warning relationship paraphrase", "Do retained warnings relate to Pods that are not ready?", QueryIntentWarningEvents, false},
		{"warning workload association paraphrase", "Which warnings map onto unhealthy workloads?", QueryIntentWarningEvents, false},
		{"warning filtered by health state", "List warning events for unhealthy Pods.", QueryIntentWarningEvents, false},
		{"compound warning and health", "Show warnings in apps and tell me whether any workloads are unhealthy.", QueryIntentWarningEvents, false},
		{"compound count and correlation", "How many Pods are ready, and which warnings correlate with unhealthy workloads?", QueryIntentPodCount, false},
		{"memory-limit ranking is not utilization", "Rank workloads by memory-limit utilization.", QueryIntentResourceRanking, false},
		{"memory-limit risk cannot be misrouted to health", "Which workloads are at risk of exceeding their memory limits?", QueryIntentClusterHealth, false},
		{"memory-limit leaders are not risk", "Which Pods are closest to their memory limits?", QueryIntentPodResourceLeaders, false},
		{"simple warning inventory", "List currently retained warning events in apps.", QueryIntentWarningEvents, true},
		{"simple pod count paraphrase", "How many Pods have a Ready condition in apps?", QueryIntentPodCount, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := Request{Source: SourceHTTPAsk, Question: tc.question}
			classification := QueryClassification{Intent: tc.intent, Recognized: true}
			switch tc.intent {
			case QueryIntentPodCount:
				classification.Arguments = QueryArguments{Namespace: "apps", PodState: "ready"}
			case QueryIntentResourceRanking:
				classification.Arguments = QueryArguments{Resource: "memory", WorkloadKind: "workload"}
			case QueryIntentPodResourceLeaders:
				classification.Arguments.Resource = "memory"
			default:
				classification.Arguments.Namespace = "apps"
			}
			_, _, outcome, ok := prepareTypedQuery(req, classification, true, 8192)
			if ok != tc.want {
				t.Fatalf("typed eligibility=%v, want %v (outcome=%q)", ok, tc.want, outcome)
			}
			if !tc.want && outcome == "recognized" {
				t.Fatalf("partial typed interpretation was accepted: %q", tc.question)
			}
		})
	}
}

func TestClassifierPromptRequiresWholeRequestCoverage(t *testing.T) {
	prompt := queryClassifierPrompt()
	for _, phrase := range []string{"entire operator request", "every clause", "correlation", "single intent answers the whole request", "return unknown"} {
		if !strings.Contains(prompt, phrase) {
			t.Errorf("classifier prompt missing %q", phrase)
		}
	}
}

func TestPrepareTypedQueryRoutesRecognizedAndFallsBackForUnknown(t *testing.T) {
	req := Request{Source: SourceHTTPAsk, Question: "How many pods are ready?"}
	classification := QueryClassification{Intent: QueryIntentPodCount, Recognized: true, Arguments: QueryArguments{PodState: "ready"}}
	normalized, call, outcome, ok := prepareTypedQuery(req, classification, true, 8192)
	if !ok || outcome != "recognized" || normalized.Intent != QueryIntentPodCount || call.Function.Name != "list_workloads" {
		t.Fatalf("recognized query did not route: normalized=%+v call=%+v outcome=%s ok=%v", normalized, call, outcome, ok)
	}

	unknown := QueryClassification{Intent: QueryIntentUnknown, Recognized: false}
	if _, _, outcome, ok := prepareTypedQuery(req, unknown, true, 8192); ok || outcome != "unsupported" {
		t.Fatalf("unknown query bypassed fallback path: outcome=%s ok=%v", outcome, ok)
	}
	if _, _, outcome, ok := prepareTypedQuery(req, classification, false, 8192); ok || outcome != "tools_unavailable" {
		t.Fatalf("query routed without Kubernetes tools: outcome=%s ok=%v", outcome, ok)
	}
}

func TestApplyClassificationBudgetPreservesFallbackAuditTrail(t *testing.T) {
	classification := QueryClassification{
		Intent: QueryIntentUnknown, Provider: "agentgateway", Model: "test-model", RequestID: "request-1", FallbackUsed: true,
	}
	budget := BudgetMetadata{ExecutionMode: "agent_fallback"}
	applyClassificationBudget(&budget, classification, "classifier_error")
	if budget.ClassificationCalls != 1 || budget.ClassificationOutcome != "classifier_error" || budget.QueryIntent != QueryIntentUnknown || budget.ClassifierProvider != "agentgateway" || budget.ClassifierModel != "test-model" || budget.ClassifierRequestID != "request-1" || !budget.ClassifierFallbackUsed || budget.ExecutionMode != "agent_fallback" {
		t.Fatalf("classification audit trail missing: %+v", budget)
	}
	if budget.FallbackUsed {
		t.Fatal("classifier provider fallback must not overwrite agent model fallback metadata")
	}
}

func TestTypedPodCountCallAndRenderingDistinguishRunningFromReady(t *testing.T) {
	for _, state := range []string{"running", "ready"} {
		t.Run(state, func(t *testing.T) {
			classification := QueryClassification{Intent: QueryIntentPodCount, Recognized: true, Provider: "agentgateway", Model: "test",
				Arguments: QueryArguments{Namespace: "apps", NameContains: "api", PodState: state}}
			call, err := typedQueryToolCall(classification, 8192)
			if err != nil {
				t.Fatal(err)
			}
			if call.Function.Name != "list_workloads" || !strings.Contains(call.Function.Arguments, `"pod_status":"`+state+`"`) || !strings.Contains(call.Function.Arguments, `"include_items":false`) {
				t.Fatalf("unexpected tool call: %+v", call)
			}
			content := `{"ok":true,"result":{"matched_count":2,"returned_count":0,"truncated":false,"count_complete":true,"items":[]}}`
			generation := renderTypedQuery(classification, ToolResult{Name: "list_workloads", Content: content, Outcome: EvidenceSuccess})
			if generation.Budget.StopReason != "" || generation.Budget.ExecutionMode != "typed_query" || generation.Budget.QueryIntent != QueryIntentPodCount || generation.Budget.QueryTool != "list_workloads" || generation.Budget.ClassificationCalls != 1 || !strings.Contains(generation.Answer, "Found 2 "+state+" Pods") || !strings.Contains(generation.Answer, "namespace 'apps'") {
				t.Fatalf("unexpected generation: %+v", generation)
			}
		})
	}
}

func TestTypedQueryNeverTurnsIncompleteEvidenceIntoZeroOrHealthy(t *testing.T) {
	podClassification := QueryClassification{Intent: QueryIntentPodCount, Recognized: true, Arguments: QueryArguments{PodState: "all"}}
	pod := renderTypedQuery(podClassification, ToolResult{Name: "list_workloads", Content: `{"ok":true,"result":{"matched_count":0,"count_complete":false}}`, Outcome: EvidenceSuccess})
	if pod.Budget.Outcome != "inconclusive" || strings.Contains(pod.Answer, "Found 0") {
		t.Fatalf("incomplete count became zero: %+v", pod)
	}

	healthClassification := QueryClassification{Intent: QueryIntentClusterHealth, Recognized: true}
	healthContent := `{"ok":true,"result":{"complete":false,"nodes":{"total":1,"coverage":{"outcome":"success","complete":true}},"pods":{"total":0,"coverage":{"outcome":"forbidden","complete":false}},"deployments":{"coverage":{"outcome":"success","complete":true}},"statefulsets":{"coverage":{"outcome":"success","complete":true}},"daemonsets":{"coverage":{"outcome":"success","complete":true}},"warning_events":{"coverage":{"outcome":"success","complete":true}}}}`
	health := renderTypedQuery(healthClassification, ToolResult{Name: "get_cluster_health", Content: healthContent, Outcome: EvidenceSuccess})
	if health.Budget.Outcome != "inconclusive" || strings.Contains(health.Answer, "is healthy") || !strings.Contains(health.Answer, "incomplete") || !strings.Contains(health.Answer, "Nodes: 1 total") || !strings.Contains(health.Answer, "Pods: complete counts unavailable") || strings.Contains(health.Answer, "Pods: 0 total") {
		t.Fatalf("partial health became healthy: %+v", health)
	}

	forbidden := renderTypedQuery(podClassification, ToolResult{Name: "list_workloads", Content: `{"ok":false}`, Outcome: EvidenceForbidden})
	if forbidden.Budget.Outcome != "inconclusive" || strings.Contains(forbidden.Answer, "0") || !strings.Contains(forbidden.Answer, "forbidden") {
		t.Fatalf("forbidden evidence rendered incorrectly: %+v", forbidden)
	}
}

func TestPodResourceLeadersExactQuestionUsesTypedSingleToolPath(t *testing.T) {
	llm := &recordingQueryLLM{response: AgentResponse{
		Message:  AgentMessage{Content: `{"intent":"pod_resource_leaders","arguments":{"namespace":"","name_contains":"","label_selector":"","pod_state":"","resource":"","workload_kind":"","flux_kind":""},"recognized":true,"ambiguous":false}`},
		Provider: "agentgateway", Model: "test-model", Usage: TokenUsage{InputTokens: 12, OutputTokens: 8, TotalTokens: 20}, Attempts: 1,
	}}
	req := Request{Question: "Whats the pod that is using the most resources?", Source: SourceHTTPAsk}
	classification, err := newLLMQueryClassifier(llm).Classify(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	// Do not force EvidenceSuccess: exercise inference from the same shape as
	// the reported production failure (anonymized resource identities).
	tools := &recordingTypedQueryTools{result: ToolResult{Content: `{"ok":true,"result":{"complete":true,"metrics_available":true,"state":"data","selected_pod_count":144,"metrics_pod_count":140,"correlated_pod_count":140,"pods_without_metrics_count":4,"matched_workload_count":103,"returned_count":27,"truncated":true,"pod_leaders":{"cpu":{"namespace":"apps","name":"cpu-pod","cpu_millicores":{"usage":549},"memory_bytes":{"usage":3196452864}},"memory":{"namespace":"data","name":"memory-pod","cpu_millicores":{"usage":374},"memory_bytes":{"usage":4422078464}},"complete":false,"measured_pods":140,"cpu_ties":1,"memory_ties":1},"workloads":[]}}`}}
	_, generation, outcome, ok := ExecuteTypedQuery(context.Background(), req, classification, tools, 4096)
	if !ok || outcome != "recognized" {
		t.Fatalf("typed query not executed: ok=%v outcome=%s", ok, outcome)
	}
	if len(llm.requests) != 1 || len(tools.calls) != 1 || tools.calls[0].Function.Name != "get_resource_utilization" {
		t.Fatalf("calls: classifier=%d tools=%+v", len(llm.requests), tools.calls)
	}
	if !strings.Contains(generation.Answer, "Observed CPU leader: 'apps/cpu-pod' at 549 millicores") || !strings.Contains(generation.Answer, "Observed Memory leader: 'data/memory-pod' at 4422078464 bytes") || !strings.Contains(generation.Answer, "140/144 Pods measured") || !strings.Contains(generation.Answer, "not guaranteed global maxima") {
		t.Fatalf("unexpected answer: %s", generation.Answer)
	}
	if generation.Confidence != "medium" || generation.Budget.Outcome != "answered" || generation.Budget.StopReason != "" || len(generation.ToolsUsed) != 1 || generation.ToolsUsed[0] != "get_resource_utilization" || len(generation.Evidence) != 1 || generation.Evidence[0].Outcome != EvidencePartial {
		t.Fatalf("usable partial result was not preserved: %+v", generation)
	}
	if generation.Budget.ClassificationCalls != 1 || generation.Budget.ToolCallsUsed != 1 || generation.Budget.RoundsUsed != 0 || generation.Budget.QualityReviews != 0 || generation.Budget.ExecutionMode != "typed_query" || generation.Budget.QueryIntent != QueryIntentPodResourceLeaders {
		t.Fatalf("unexpected typed budget: %+v", generation.Budget)
	}
}

func TestPodResourceLeaderRenderingCompletePartialEmptyAndUnavailable(t *testing.T) {
	base := QueryClassification{Intent: QueryIntentPodResourceLeaders, Recognized: true}
	complete := `{"ok":true,"result":{"metrics_available":true,"state":"data","pod_leaders":{"cpu":{"namespace":"apps","name":"cpu-pod","cpu_millicores":{"usage":900},"memory_bytes":{"usage":1048576}},"memory":{"namespace":"apps","name":"memory-pod","cpu_millicores":{"usage":100},"memory_bytes":{"usage":536870912}},"complete":true,"measured_pods":2,"cpu_ties":1,"memory_ties":1}}}`

	cpuOnly := base
	cpuOnly.Arguments.Resource = "cpu"
	generation := renderTypedQuery(cpuOnly, ToolResult{Name: "get_resource_utilization", Content: complete, Outcome: EvidenceSuccess})
	if generation.Budget.StopReason != "" || !strings.Contains(generation.Answer, "CPU leader: 'apps/cpu-pod' at 900 millicores") || strings.Contains(generation.Answer, "Memory leader") {
		t.Fatalf("complete CPU rendering failed: %+v", generation)
	}

	memoryOnly := base
	memoryOnly.Arguments.Resource = "memory"
	generation = renderTypedQuery(memoryOnly, ToolResult{Name: "get_resource_utilization", Content: complete, Outcome: EvidenceSuccess})
	if !strings.Contains(generation.Answer, "Memory leader: 'apps/memory-pod' at 536870912 bytes (512 MiB)") || strings.Contains(generation.Answer, "CPU leader") {
		t.Fatalf("complete memory rendering failed: %+v", generation)
	}

	partial := strings.Replace(complete, `"complete":true`, `"complete":false`, 1)
	generation = renderTypedQuery(base, ToolResult{Name: "get_resource_utilization", Content: partial, Outcome: EvidencePartial})
	if generation.Confidence != "medium" || generation.Budget.Outcome != "answered" || !strings.Contains(generation.Answer, "Observed CPU leader") || !strings.Contains(generation.Answer, "observed leaders, not guaranteed global maxima") {
		t.Fatalf("partial rendering failed: %+v", generation)
	}

	empty := `{"ok":true,"result":{"metrics_available":true,"state":"empty","empty_reason":"no_pod_metrics","pod_leaders":{"complete":false,"measured_pods":0}}}`
	generation = renderTypedQuery(base, ToolResult{Name: "get_resource_utilization", Content: empty, Outcome: EvidenceSuccess})
	if generation.Budget.StopReason != "typed_query_empty_metrics" || !strings.Contains(generation.Answer, "no Pod usage samples") {
		t.Fatalf("empty metrics rendering failed: %+v", generation)
	}

	generation = renderTypedQuery(base, ToolResult{Name: "get_resource_utilization", Content: `{"ok":false,"error_class":"unavailable"}`, Outcome: EvidenceUnavailable})
	if generation.Budget.StopReason != "typed_query_unavailable" || !strings.Contains(generation.Answer, "Kubernetes Metrics API is unavailable") {
		t.Fatalf("unavailable metrics rendering failed: %+v", generation)
	}
}

func TestPodResourceLeadersPartialEnvelopeSafety(t *testing.T) {
	classification := QueryClassification{Intent: QueryIntentPodResourceLeaders, Recognized: true}
	for _, content := range []string{
		`{"ok":true,"truncated":true,"preview":"cut off JSON"}`,
		`{"ok":false,"result":{"metrics_available":true}}`,
		`{"ok":true,"result":`,
	} {
		generation := renderTypedQuery(classification, ToolResult{Name: "get_resource_utilization", Content: content, Outcome: EvidencePartial})
		if generation.Budget.Outcome != "inconclusive" || len(generation.ToolsUsed) != 0 || strings.Contains(generation.Answer, "CPU leader:") || strings.Contains(generation.Answer, "Memory leader:") {
			t.Fatalf("unusable partial evidence rendered as a finding: %+v", generation)
		}
	}
}

func TestPodResourceLeadersDetailTruncationDoesNotInvalidateCompleteRanking(t *testing.T) {
	classification := QueryClassification{Intent: QueryIntentPodResourceLeaders, Recognized: true}
	content := `{"ok":true,"result":{"complete":true,"metrics_available":true,"state":"data","selected_pod_count":1,"truncated":true,"pod_leaders":{"cpu":{"namespace":"apps","name":"pod-0","cpu_millicores":{"usage":100}},"memory":{"namespace":"apps","name":"pod-0","memory_bytes":{"usage":1048576}},"complete":true,"measured_pods":1,"cpu_ties":1,"memory_ties":1}}}`
	generation := renderTypedQuery(classification, ToolResult{Name: "get_resource_utilization", Content: content})
	if generation.Budget.Outcome != "answered" || generation.Confidence != "high" || len(generation.ToolsUsed) != 1 || !strings.Contains(generation.Answer, "CPU leader: 'apps/pod-0'") || strings.Contains(generation.Answer, "not guaranteed global maxima") {
		t.Fatalf("detail truncation invalidated complete ranking: %+v", generation)
	}
}

func TestPodResourceLeaderWithoutSpecificResourceDoesNotFallBack(t *testing.T) {
	req := Request{Source: SourceHTTPAsk, Question: "Which pod uses the most resources?"}
	classification := QueryClassification{Intent: QueryIntentPodResourceLeaders, Recognized: true}
	normalized, call, outcome, ok := prepareTypedQuery(req, classification, true, 8192)
	if !ok || outcome != "recognized" || normalized.Arguments.Resource != "" || call.Function.Name != "get_resource_utilization" {
		t.Fatalf("general resource query fell back: normalized=%+v call=%+v outcome=%s ok=%v", normalized, call, outcome, ok)
	}
}

func TestTypedFluxRenderingRequiresCompleteCount(t *testing.T) {
	classification := QueryClassification{Intent: QueryIntentFluxNotReady, Recognized: true, Arguments: QueryArguments{FluxKind: "helmrelease", Namespace: "flux-system"}}
	result := typedFluxResult{MatchedCount: 1, ReturnedCount: 1, CountComplete: true}
	result.Items = append(result.Items, struct {
		Kind      string `json:"kind"`
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
		Ready     bool   `json:"ready"`
	}{Kind: "HelmRelease", Namespace: "flux-system", Name: "payments"})
	raw, err := json.Marshal(map[string]any{"ok": true, "result": result})
	if err != nil {
		t.Fatal(err)
	}
	generation := renderTypedQuery(classification, ToolResult{Name: "list_flux_resources", Content: string(raw), Outcome: EvidenceSuccess})
	if generation.Budget.StopReason != "" || !strings.Contains(generation.Answer, "Found 1 not-ready Flux helmrelease resource") || !strings.Contains(generation.Answer, "'flux-system/payments'") {
		t.Fatalf("unexpected Flux generation: %+v", generation)
	}

	result.CountComplete = false
	raw, _ = json.Marshal(map[string]any{"ok": true, "result": result})
	generation = renderTypedQuery(classification, ToolResult{Name: "list_flux_resources", Content: string(raw), Outcome: EvidenceSuccess})
	if generation.Budget.Outcome != "inconclusive" || strings.Contains(generation.Answer, "Found 1") {
		t.Fatalf("incomplete Flux count rendered as exact: %+v", generation)
	}
}

func TestWarningEventsExactQuestionUsesTypedSingleToolPath(t *testing.T) {
	llm := &recordingQueryLLM{response: AgentResponse{
		Message:  AgentMessage{Content: `{"intent":"warning_events","arguments":{"namespace":"","name_contains":"","label_selector":"","pod_state":"","resource":"","workload_kind":"","flux_kind":""},"recognized":true,"ambiguous":false}`},
		Provider: "agentgateway", Model: "test-model", Usage: TokenUsage{InputTokens: 12, OutputTokens: 8, TotalTokens: 20}, Attempts: 1,
	}}
	req := Request{Question: "What are the warning events in the cluster?", Source: SourceHTTPAsk}
	classification, err := newLLMQueryClassifier(llm).Classify(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	// Anonymized fixture reproduces the four retained events from the reported
	// failure, including unavailable occurrence counts and timestamps.
	tools := &recordingTypedQueryTools{result: ToolResult{Content: `{"ok":true,"result":{"matched_count":4,"returned_count":4,"count_complete":true,"truncated":false,"items":[{"namespace":"apps","involved_kind":"Pod","involved_name":"api-0","reason":"Unhealthy","message":"Readiness probe failed: connection refused","count":1,"last_timestamp":"2026-12-07T02:34:06Z"},{"namespace":"data","involved_kind":"ClickHouseCluster","involved_name":"db","reason":"ClickHouseWarning","message":"Process user does not match data owner","count":0,"first_timestamp":"0001-01-01T00:00:00Z","last_timestamp":"2026-12-07T01:05:45Z"},{"namespace":"data","involved_kind":"ClickHouseCluster","involved_name":"db","reason":"ClickHouseWarning","message":"rseq not enabled","count":0,"last_timestamp":"0001-01-01T00:00:00Z"},{"namespace":"data","involved_kind":"ClickHouseCluster","involved_name":"db","reason":"ClickHouseWarning","message":"Delay accounting disabled","count":0}]}}`}}
	_, generation, outcome, ok := ExecuteTypedQuery(context.Background(), req, classification, tools, 8192)
	if !ok || outcome != "recognized" || len(llm.requests) != 1 || len(tools.calls) != 1 || tools.calls[0].Function.Name != "list_warning_events" {
		t.Fatalf("unexpected route: outcome=%s ok=%v classifier=%d tools=%+v", outcome, ok, len(llm.requests), tools.calls)
	}
	for _, want := range []string{"Found 4 retained Kubernetes Warning event records across all namespaces", "Readiness probe failed", "Process user does not match data owner", "rseq not enabled", "Delay accounting disabled", "2026-12-07T02:34:06Z", "2026-12-07T01:05:45Z"} {
		if !strings.Contains(generation.Answer, want) {
			t.Fatalf("missing %q in answer: %s", want, generation.Answer)
		}
	}
	if strings.Contains(generation.Answer, "0001-") || strings.Contains(generation.Answer, "reported count: 0") {
		t.Fatalf("unknown timestamp or count rendered as known: %s", generation.Answer)
	}
	if generation.Budget.Outcome != "answered" || generation.Budget.ExecutionMode != "typed_query" || generation.Budget.ClassificationCalls != 1 || generation.Budget.ToolCallsUsed != 1 || generation.Budget.RoundsUsed != 0 || generation.Budget.QualityReviews != 0 {
		t.Fatalf("unexpected budget: %+v", generation.Budget)
	}
}

func TestWarningEventsNamespaceAndUnsupportedScope(t *testing.T) {
	req := Request{Source: SourceHTTPAsk, Question: "List warning events in apps"}
	classification := QueryClassification{Intent: QueryIntentWarningEvents, Recognized: true, Arguments: QueryArguments{Namespace: "apps"}}
	_, call, outcome, ok := prepareTypedQuery(req, classification, true, 8192)
	if !ok || outcome != "recognized" || !strings.Contains(call.Function.Arguments, `"namespace":"apps"`) {
		t.Fatalf("namespace scope not preserved: %+v %s", call, outcome)
	}
	for _, args := range []QueryArguments{{NameContains: "api"}, {LabelSelector: "app=api"}, {PodState: "pending"}} {
		invalid := classification
		invalid.Arguments = args
		if _, _, _, ok := prepareTypedQuery(req, invalid, true, 8192); ok {
			t.Fatalf("unsupported filter accepted: %+v", args)
		}
	}
	req.Target = &Target{Namespace: "apps", Name: "api-0", Kind: "Pod"}
	if _, _, _, ok := prepareTypedQuery(req, classification, true, 8192); ok {
		t.Fatal("resource target silently widened to namespace")
	}
}

func TestWarningEventsEmptyAndUnusableEvidence(t *testing.T) {
	classification := QueryClassification{Intent: QueryIntentWarningEvents, Recognized: true, Arguments: QueryArguments{Namespace: "apps"}}
	empty := renderTypedQuery(classification, ToolResult{Name: "list_warning_events", Content: `{"ok":true,"result":{"matched_count":0,"returned_count":0,"count_complete":true,"truncated":false,"items":[]}}`})
	if empty.Budget.Outcome != "answered" || !strings.Contains(empty.Answer, "Found 0 retained Kubernetes Warning event records in namespace") || len(empty.Uncertainty) != 0 {
		t.Fatalf("unexpected empty list answer: %+v", empty)
	}
	for _, result := range []ToolResult{
		{Name: "list_warning_events", Content: `{"ok":false}`, Outcome: EvidenceForbidden},
		{Name: "list_warning_events", Content: `{"ok":true,"truncated":true,"preview":"["}`},
		{Name: "list_warning_events", Content: `{"ok":true,"result":null}`},
		{Name: "list_warning_events", Content: `{"ok":true,"result":{"matched_count":1,"returned_count":1,"count_complete":true,"truncated":false,"items":[{"namespace":"other","involved_kind":"Pod","involved_name":"api","reason":"Unhealthy"}]}}`},
	} {
		generation := renderTypedQuery(classification, result)
		if generation.Budget.Outcome != "inconclusive" || strings.Contains(generation.Answer, "Found 0") {
			t.Fatalf("unusable evidence became successful list: %+v", generation)
		}
	}
}

func TestWarningEventsPreserveUsablePartialDetails(t *testing.T) {
	classification := QueryClassification{Intent: QueryIntentWarningEvents, Recognized: true}
	for _, tc := range []struct {
		name, content, want string
		outcome             string
	}{
		{"detail limit", `{"ok":true,"result":{"matched_count":4,"returned_count":1,"count_complete":true,"truncated":true,"items":[{"namespace":"apps","involved_kind":"Pod","involved_name":"api","reason":"Unhealthy"}]}}`, "Showing 1 of 4 observed records", "answered"},
		{"partial scan", `{"ok":true,"result":{"matched_count":1,"returned_count":1,"count_complete":false,"truncated":false,"items":[{"namespace":"apps","involved_kind":"Pod","involved_name":"api","reason":"Unhealthy"}]}}`, "the total is unknown", "answered"},
		{"empty partial scan", `{"ok":true,"result":{"matched_count":0,"returned_count":0,"count_complete":false,"truncated":false,"items":[]}}`, "the total is unknown", "inconclusive"},
		{"all details omitted", `{"ok":true,"result":{"matched_count":4,"returned_count":0,"count_complete":true,"truncated":true,"items":[]}}`, "Showing 0 of 4 observed records", "inconclusive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			generation := renderTypedQuery(classification, ToolResult{Name: "list_warning_events", Content: tc.content})
			if generation.Budget.Outcome != tc.outcome || !strings.Contains(generation.Answer, tc.want) || len(generation.Uncertainty) == 0 || len(generation.Evidence) != 1 || generation.Evidence[0].Outcome != EvidencePartial {
				t.Fatalf("unexpected partial warning answer: %+v", generation)
			}
		})
	}
}

func TestTypedFluxPreservesExactCountWhenDetailRowsAreTruncated(t *testing.T) {
	classification := QueryClassification{Intent: QueryIntentFluxNotReady, Recognized: true, Arguments: QueryArguments{Namespace: "flux-system", FluxKind: "helmrelease"}}
	content := `{"ok":true,"result":{"matched_count":9,"returned_count":0,"count_complete":true,"truncated":true,"items":[]}}`
	generation := renderTypedQuery(classification, ToolResult{Name: "list_flux_resources", Content: content})
	if generation.Budget.Outcome != "answered" || !strings.Contains(generation.Answer, "Found 9 not-ready") || len(generation.Uncertainty) == 0 {
		t.Fatalf("lost usable count: %+v", generation)
	}
}

func TestPartialCountQueriesNeverInferZeroFromMissingMetadata(t *testing.T) {
	for _, intent := range []string{QueryIntentPodCount, QueryIntentPodIssues, QueryIntentFluxNotReady} {
		classification := QueryClassification{Intent: intent, Recognized: true, Arguments: QueryArguments{Namespace: "apps", PodState: "pending", FluxKind: "helmrelease"}}
		for _, content := range []string{
			"",
			`{"ok":true,"result":null}`,
			`{"ok":true,"result":{"count_complete":true,"truncated":true,"items":[]}}`,
			`{"ok":true,"result":{"matched_count":0,"count_complete":false,"truncated":true,"items":[]}}`,
		} {
			got := renderTypedQuery(classification, ToolResult{Name: "test", Outcome: EvidencePartial, Content: content})
			if got.Budget.Outcome != "inconclusive" || strings.Contains(got.Answer, "Found 0") {
				t.Fatalf("%s accepted absent evidence: %+v", intent, got)
			}
		}
	}
}

func TestTypedResourceRankingUsesOneToolAndQualifiesCoverage(t *testing.T) {
	req := Request{Source: SourceHTTPAsk, Question: "Top 2 pods by CPU usage in apps"}
	classification := QueryClassification{Intent: QueryIntentResourceRanking, Recognized: true, Arguments: QueryArguments{Namespace: "apps", WorkloadKind: "pod", Resource: "cpu", RankLimit: 2}}
	tools := &recordingTypedQueryTools{result: ToolResult{Content: `{"ok":true,"result":{"kind":"pod","metric":"cpu","order":"descending","complete":false,"count_complete":false,"scan_complete":true,"eligible_pods":3,"measured_pods":2,"requested_limit":2,"observed_count":2,"returned_count":2,"truncated":false,"items":[{"kind":"Pod","namespace":"apps","name":"z","cpu_millicores":{"usage":90}},{"kind":"Pod","namespace":"apps","name":"a","cpu_millicores":{"usage":0}}]}}`}}
	_, generation, outcome, ok := ExecuteTypedQuery(context.Background(), req, classification, tools, 8192)
	if !ok || outcome != "recognized" || len(tools.calls) != 1 || tools.calls[0].Function.Name != "rank_resource_usage" || generation.Budget.Outcome != "answered" || generation.Budget.RoundsUsed != 0 {
		t.Fatalf("typed ranking failed: %+v", generation)
	}
	for _, want := range []string{"apps/z", "90 millicores", "0 millicores", "2/3", "not guaranteed"} {
		if !strings.Contains(generation.Answer, want) {
			t.Fatalf("missing %q: %s", want, generation.Answer)
		}
	}
}

func TestTypedRankingRejectsWrongMetricAndDuplicateOrMisorderedRows(t *testing.T) {
	classification := QueryClassification{Intent: QueryIntentResourceRanking, Recognized: true, Arguments: QueryArguments{Namespace: "apps", WorkloadKind: "pod", Resource: "memory", RankLimit: 2}}
	prefix := `{"ok":true,"result":{"kind":"pod","metric":"memory","order":"descending","complete":true,"scan_complete":true,"eligible_pods":2,"measured_pods":2,"requested_limit":2,"observed_count":2,"returned_count":2,"truncated":false,"items":`
	for _, rows := range []string{
		`[{"kind":"Pod","namespace":"apps","name":"a","cpu_millicores":{"usage":90}},{"kind":"Pod","namespace":"apps","name":"b","cpu_millicores":{"usage":10}}]`,
		`[{"kind":"Pod","namespace":"apps","name":"a","memory_bytes":{"usage":1}},{"kind":"Pod","namespace":"apps","name":"b","memory_bytes":{"usage":2}}]`,
		`[{"kind":"Pod","namespace":"apps","name":"b","memory_bytes":{"usage":2}},{"kind":"Pod","namespace":"apps","name":"b","memory_bytes":{"usage":1}}]`,
		`[{"kind":"Pod","namespace":"apps","name":"b","memory_bytes":{"usage":1}},{"kind":"Pod","namespace":"apps","name":"a","memory_bytes":{"usage":1}}]`,
	} {
		got := renderTypedQuery(classification, ToolResult{Name: "rank_resource_usage", Content: prefix + rows + "}}"})
		if got.Budget.Outcome != "inconclusive" {
			t.Fatalf("accepted malformed ranking: %+v", got)
		}
	}
}

func TestInvalidClassifierOutputRetainsProviderUsage(t *testing.T) {
	llm := &recordingQueryLLM{response: AgentResponse{Message: AgentMessage{Content: "invalid JSON"}, Provider: "test", Model: "model", Usage: TokenUsage{InputTokens: 20, OutputTokens: 10, TotalTokens: 30}, Attempts: 1}}
	got, err := newLLMQueryClassifier(llm).Classify(context.Background(), Request{Question: "inspect", Source: SourceHTTPAsk})
	if err == nil || got.Intent != QueryIntentUnknown || got.Recognized || got.Usage.TotalTokens != 30 || got.Attempts != 1 {
		t.Fatalf("invalid classifier output lost usage: %+v err=%v", got, err)
	}
}

func TestAdvisoryClassificationDoesNotPrepareKubernetesTool(t *testing.T) {
	req := Request{Source: SourceHTTPAsk, Question: "What should I do about ClickHouse warnings involving a mismatch between the process user and data directory owner, disabled rseq, and disabled Linux delay accounting?"}
	classification := QueryClassification{Intent: QueryIntentAdvisory, Recognized: true}
	if !isAdvisoryRequest(req, classification) {
		t.Fatal("supplied-observation advice not recognized")
	}
	_, call, outcome, execute := prepareTypedQuery(req, classification, true, 8192)
	if execute || call.Function.Name != "" || outcome != "recognized" {
		t.Fatalf("advice prepared a live query: %+v %s", call, outcome)
	}
	for _, tc := range []struct {
		req            Request
		classification QueryClassification
	}{
		{Request{Source: SourceHTTPAlert}, classification},
		{Request{Source: SourceKubernetesDetector}, classification},
		{Request{Source: SourceHTTPAsk, Target: &Target{Namespace: "apps", Name: "api"}}, classification},
		{req, QueryClassification{Intent: QueryIntentAdvisory, Recognized: true, Ambiguous: true}},
		{req, QueryClassification{Intent: QueryIntentAdvisory, Recognized: true, Arguments: QueryArguments{Namespace: "apps"}}},
		{req, QueryClassification{Intent: QueryIntentUnknown}},
		{req, QueryClassification{Intent: QueryIntentPodCount, Recognized: true}},
	} {
		if isAdvisoryRequest(tc.req, tc.classification) {
			t.Fatalf("unsafe or unsupported request treated as advisory: %+v", tc)
		}
	}
}

func TestTypedClusterHealthPreservesCompleteCountsWithBoundedWarningDetails(t *testing.T) {
	// Production regression: complete scan, 66 warnings, 10 retained details.
	// Do not force EvidenceSuccess; exercise the actual outcome inference.
	content := `{"ok":true,"result":{"complete":true,"api_server_reachable":true,"nodes":{"total":6,"ready":6,"coverage":{"outcome":"success","complete":true}},"pods":{"total":147,"ready":140,"running":140,"not_ready":1,"pending":1,"succeeded":6,"unhealthy_count":1,"coverage":{"outcome":"success","complete":true},"unhealthy":[{"kind":"Pod","namespace":"apps","name":"migrator","reason":"PodInitializing"}]},"deployments":{"total":80,"healthy":80,"degraded":0,"coverage":{"outcome":"success","complete":true}},"statefulsets":{"total":19,"healthy":19,"degraded":0,"coverage":{"outcome":"success","complete":true}},"daemonsets":{"total":7,"healthy":7,"degraded":0,"coverage":{"outcome":"success","complete":true}},"warning_events":{"coverage":{"outcome":"success","complete":true},"matched_count":66,"returned_count":10,"truncated":true,"items":[{},{},{},{},{},{},{},{},{},{}]}}}`
	result := ToolResult{Name: "get_cluster_health", Content: content}
	if inferToolOutcome(result) != EvidencePartial {
		t.Fatal("fixture no longer exercises partial evidence gate")
	}
	health := renderTypedQuery(QueryClassification{Intent: QueryIntentClusterHealth, Recognized: true}, result)
	if health.Budget.Outcome != "answered" || health.Budget.StopReason != "" || len(health.ToolsUsed) != 1 || health.Confidence != "high" || health.Evidence[0].Outcome != EvidencePartial {
		t.Fatalf("complete health counts discarded: %+v", health)
	}
	for _, want := range []string{"Cluster health is degraded", "Nodes: 6 total, 0 not ready", "Pods: 147 total, 140 running, 140 ready, 1 pending", "6 succeeded", "0 Deployments, 0 StatefulSets, 0 DaemonSets", "Warning events: 66 retained records", "details for 10 of 66 records"} {
		if !strings.Contains(health.Answer, want) {
			t.Errorf("health missing %q: %s", want, health.Answer)
		}
	}
	degraded := renderTypedQuery(QueryClassification{Intent: QueryIntentDegradedWorkloads, Recognized: true, Arguments: QueryArguments{WorkloadKind: "all"}}, result)
	if degraded.Budget.Outcome != "answered" || !strings.Contains(degraded.Answer, "Found 0 degraded workloads") {
		t.Fatalf("unrelated warning truncation invalidated workload counts: %+v", degraded)
	}
	warningsOnly := strings.Replace(content, `"unhealthy_count":1`, `"unhealthy_count":0`, 1)
	warningsOnly = strings.Replace(warningsOnly, `"not_ready":1,"pending":1`, `"not_ready":0,"pending":0`, 1)
	warningsOnly = strings.Replace(warningsOnly, `"total":147`, `"total":146`, 1)
	warningsOnly = strings.Replace(warningsOnly, `"unhealthy":[{"kind":"Pod","namespace":"apps","name":"migrator","reason":"PodInitializing"}]`, `"unhealthy":[]`, 1)
	healthy := renderTypedQuery(QueryClassification{Intent: QueryIntentClusterHealth, Recognized: true}, ToolResult{Name: result.Name, Content: warningsOnly})
	if healthy.Budget.Outcome != "answered" || !strings.Contains(healthy.Answer, "healthy for observed Kubernetes API state, with retained warnings") {
		t.Fatalf("retained warnings alone marked cluster degraded: %+v", healthy)
	}

	// Partial envelope is not a usable structured health record.
	broken := renderTypedQuery(QueryClassification{Intent: QueryIntentClusterHealth, Recognized: true}, ToolResult{Name: result.Name, Content: `{"ok":true,"truncated":true,"result":{}}`})
	if broken.Budget.Outcome != "inconclusive" || strings.Contains(broken.Answer, "Nodes: 0") {
		t.Fatalf("truncated envelope rendered as health: %+v", broken)
	}
}

func TestMissingResourceConfigExactQuestionUsesTypedQuery(t *testing.T) {
	req := Request{Source: SourceHTTPAsk, Question: "Which workloads are missing CPU or memory requests and limits?"}
	llm := &recordingQueryLLM{response: AgentResponse{Message: AgentMessage{Content: `{"intent":"missing_resource_config","arguments":{"namespace":"","name_contains":"","label_selector":"","pod_state":"","resource":"","workload_kind":"","flux_kind":"","diagnostic_kind":"","target_name":"","target_container":"","rank_limit":0},"recognized":true,"ambiguous":false}`}, Usage: TokenUsage{TotalTokens: 350}}}
	classification, err := newLLMQueryClassifier(llm).Classify(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	// Reproduce the count/detail shape of the live report; identities are synthetic.
	rows := make([]string, 38)
	for i := range rows {
		rows[i] = fmt.Sprintf(`{"namespace":"apps","pod":"api-%d","container":"main","missing_cpu_request":true,"missing_cpu_limit":false,"missing_memory_request":false,"missing_memory_limit":true}`, i)
	}
	content := `{"ok":true,"result":{"count_complete":true,"scanned_pods":140,"checked_containers":200,"matched_count":137,"returned_count":38,"truncated":true,"items":[` + strings.Join(rows, ",") + `]}}`
	tools := &recordingTypedQueryTools{result: ToolResult{Content: content}}
	_, got, outcome, ok := ExecuteTypedQuery(context.Background(), req, classification, tools, 8192)
	if !ok || outcome != "recognized" || len(tools.calls) != 1 || tools.calls[0].Function.Name != "list_missing_resource_config" || got.Budget.Outcome != "answered" || got.Budget.RoundsUsed != 0 || got.Budget.TotalTokens != 350 || got.Budget.ValidationFailures != 0 || got.Confidence != "medium" || got.Evidence[0].Outcome != EvidencePartial {
		t.Fatalf("configuration query failed: %+v outcome=%s ok=%v calls=%+v", got, outcome, ok, tools.calls)
	}
	for _, want := range []string{"137 regular Pod containers", "Showing 38 of 137", "not unique controllers", "apps/api-37", "missing CPU request, memory limit"} {
		if !strings.Contains(got.Answer, want) {
			t.Errorf("missing %q in answer: %s", want, got.Answer)
		}
	}
}

func TestMissingResourceConfigRejectsInvalidOrIncompleteResults(t *testing.T) {
	classification := QueryClassification{Intent: QueryIntentMissingResourceConfig, Recognized: true, Arguments: QueryArguments{Namespace: "apps"}}
	const zero = `{"ok":true,"result":{"count_complete":true,"scanned_pods":1,"checked_containers":1,"matched_count":0,"returned_count":0,"truncated":false,"items":[]}}`
	got := renderTypedQuery(classification, ToolResult{Name: "list_missing_resource_config", Content: zero})
	if got.Budget.Outcome != "answered" || !strings.Contains(got.Answer, "Found 0 regular Pod containers") {
		t.Fatalf("complete empty scan failed: %+v", got)
	}
	for _, content := range []string{
		strings.Replace(zero, `"count_complete":true`, `"count_complete":false`, 1),
		strings.Replace(zero, `"matched_count":0,`, "", 1),
		strings.Replace(zero, `"matched_count":0`, `"matched_count":2`, 1),
		`{"ok":true,"truncated":true,"result":{}}`,
		`{"ok":true,"result":{"count_complete":true,"scanned_pods":1,"checked_containers":1,"matched_count":1,"returned_count":1,"truncated":false,"items":[{"namespace":"other","pod":"api","container":"main","missing_cpu_request":true,"missing_cpu_limit":false,"missing_memory_request":false,"missing_memory_limit":false}]}}`,
	} {
		got := renderTypedQuery(classification, ToolResult{Name: "list_missing_resource_config", Content: content})
		if got.Budget.Outcome != "inconclusive" || strings.Contains(got.Answer, "Found 0") {
			t.Fatalf("invalid/incomplete evidence treated as exact: %+v", got)
		}
	}
	for _, args := range []QueryArguments{{Resource: "cpu"}, {WorkloadKind: "deployment"}, {Namespace: "all"}, {PodState: "running"}} {
		c := QueryClassification{Intent: QueryIntentMissingResourceConfig, Recognized: true, Arguments: args}
		if _, _, _, ok := prepareTypedQuery(Request{Source: SourceHTTPAsk}, c, true, 8192); ok {
			t.Fatalf("unsupported filter widened: %+v", args)
		}
	}
}
