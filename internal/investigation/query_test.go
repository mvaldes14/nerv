package investigation

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

type recordingQueryLLM struct {
	requests []AgentRequest
	response AgentResponse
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
	if health.Budget.Outcome != "inconclusive" || strings.Contains(health.Answer, "is healthy") || !strings.Contains(health.Answer, "incomplete") {
		t.Fatalf("partial health became healthy: %+v", health)
	}

	forbidden := renderTypedQuery(podClassification, ToolResult{Name: "list_workloads", Content: `{"ok":false}`, Outcome: EvidenceForbidden})
	if forbidden.Budget.Outcome != "inconclusive" || strings.Contains(forbidden.Answer, "0") || !strings.Contains(forbidden.Answer, "forbidden") {
		t.Fatalf("forbidden evidence rendered incorrectly: %+v", forbidden)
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
