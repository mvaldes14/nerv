package investigation

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"
)

type markerToolExecutor struct{}

func (markerToolExecutor) Definitions() []ToolDefinition { return nil }
func (markerToolExecutor) Execute(context.Context, ToolCall) ToolResult {
	panic("unexpected direct tool execution")
}

func testAgentState(budget AgentBudget) agentLoopStart {
	return agentLoopStart{
		StartedAt: time.Now().UTC(),
		Budget:    budget,
		Definitions: []ToolDefinition{{
			Type: "function",
			Function: ToolFunction{
				Name:       "list_workloads",
				Strict:     true,
				Parameters: map[string]any{"type": "object", "additionalProperties": false},
			},
		}},
	}
}

func defaultTestBudget() AgentBudget {
	return AgentBudget{
		MaxRounds:        4,
		MaxToolCalls:     6,
		Timeout:          time.Minute,
		MaxTokens:        12000,
		ToolConcurrency:  2,
		ModelTimeout:     time.Second,
		ToolTimeout:      time.Second,
		MaxEvidenceBytes: 4096,
	}
}

func completedTool(result ToolResult) <-chan dbos.StepOutcome[ToolResult] {
	ch := make(chan dbos.StepOutcome[ToolResult], 1)
	ch <- dbos.StepOutcome[ToolResult]{Result: result}
	close(ch)
	return ch
}

func TestAgentLoopSeparatesNativeCollectionFromStructuredSynthesis(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}, agentProvider: "test", agentModel: "model"}
	state := testAgentState(defaultTestBudget())
	state.Definitions = append(state.Definitions, ToolDefinition{Type: "function", Function: ToolFunction{Name: "get_cluster_health", Parameters: map[string]any{"type": "object", "additionalProperties": false}}})
	var requests []AgentRequest
	model := func(_ context.Context, round int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		requests = append(requests, request)
		if round <= 2 {
			if request.ResponseFormat != nil || len(request.Tools) == 0 || request.ToolChoice == "none" {
				t.Fatalf("collection request mixed synthesis schema or disabled tools: %+v", request)
			}
			name := []string{"list_workloads", "get_cluster_health"}[round-1]
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: name, Type: "function", Function: ToolCallFunction{Name: name, Arguments: `{}`}}}}, Usage: TokenUsage{TotalTokens: 10}}, nil
		}
		if round == 3 {
			if request.ResponseFormat != nil || len(request.Tools) == 0 {
				t.Fatalf("continuing collection request has wrong contract: %+v", request)
			}
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"untrusted premature answer"}`}, Usage: TokenUsage{TotalTokens: 10}}, nil
		}
		if len(request.Tools) != 0 || request.ToolChoice != "none" || request.ResponseFormat == nil {
			t.Fatalf("synthesis request has wrong contract: %+v", request)
		}
		return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"A workload was observed in Running phase; cluster health reports healthy.","confidence":"medium","uncertainty":["The observation is limited to collected results."],"recommended_action":"Review collected details.","evidence_used":[]}`}, Usage: TokenUsage{TotalTokens: 10}}, nil
	}
	tool := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		content := `{"ok":true,"result":{"status":"healthy"}}`
		if call.Function.Name == "list_workloads" {
			content = `{"ok":true,"result":{"items":[{"phase":"Running","namespace":"apps","name":"api-0"}]}}`
		}
		return completedTool(ToolResult{CallID: call.ID, Name: call.Function.Name, Content: content}), nil
	}
	got, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "inspect"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk}, state, model, tool)
	if err != nil || got.Budget.Outcome != "answered" || len(requests) != 4 || got.Budget.ToolCallsUsed != 2 {
		t.Fatalf("separated collection and synthesis failed: generation=%+v requests=%d err=%v", got, len(requests), err)
	}
	if strings.Contains(got.Answer, "untrusted premature") {
		t.Fatalf("collection content became final finding: %q", got.Answer)
	}
}

func TestAgentLoopRecordsUnavailableExecutorAsAttempted(t *testing.T) {
	service := &Service{agentProvider: "test", agentModel: "model"}
	modelStep := func(_ context.Context, round int, _ time.Duration, _ AgentRequest) (AgentResponse, error) {
		if round == 1 {
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "call-1", Type: "function", Function: ToolCallFunction{Name: "list_workloads", Arguments: `{}`}}}}, Usage: TokenUsage{TotalTokens: 1}}, nil
		}
		return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"Kubernetes tools are unavailable; current workload state was not collected.","confidence":"unknown","uncertainty":["Workload state could not be observed."],"recommended_action":"Restore Kubernetes tool access.","evidence_used":["http.ask"]}`}, Usage: TokenUsage{TotalTokens: 1}}, nil
	}
	toolStep := func(context.Context, int, time.Duration, ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		return nil, nil
	}
	generation, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "check workloads"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk, Summary: "check workloads"}, testAgentState(defaultTestBudget()), modelStep, toolStep)
	if err != nil {
		t.Fatal(err)
	}
	if len(generation.AttemptedTools) != 1 || generation.AttemptedTools[0] != "list_workloads" || len(generation.ToolsUsed) != 0 {
		t.Fatalf("attempted=%v successful=%v", generation.AttemptedTools, generation.ToolsUsed)
	}
	if len(generation.Evidence) != 1 || generation.Evidence[0].Outcome != EvidenceUnavailable {
		t.Fatalf("failure outcome not retained: %#v", generation.Evidence)
	}
}

func TestAgentLoopDiscoversWorkloadAndReturnsStructuredFinding(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}, agentProvider: "test", agentModel: "model"}
	round := 0
	modelStep := func(_ context.Context, _ int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		round++
		if request.MaxOutputTokens <= 0 {
			t.Fatalf("missing bounded model request: %#v", request)
		}
		if round == 1 {
			if !strings.Contains(request.Messages[1].Content, "none supplied") {
				t.Fatalf("discovery prompt missing: %s", request.Messages[1].Content)
			}
			return AgentResponse{
				Message: AgentMessage{
					Role: "assistant",
					ToolCalls: []ToolCall{{
						ID:   "call-1",
						Type: "function",
						Function: ToolCallFunction{
							Name:      "list_workloads",
							Arguments: `{"namespace":"","kind":"all","label_selector":"","name_contains":"vault","include_items":true,"limit":20,"max_bytes":4096}`,
						},
					}},
				},
				Provider: "test", Model: "model", Attempts: 1, Usage: TokenUsage{InputTokens: 100, OutputTokens: 20, TotalTokens: 120},
			}, nil
		}
		if round == 2 {
			if len(request.Tools) != 1 || request.ResponseFormat != nil {
				t.Fatalf("collection continuation mixed in synthesis schema: %#v", request)
			}
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: "Collection complete; synthesize the observed result."}, Usage: TokenUsage{TotalTokens: 10}}, nil
		}
		if len(request.Tools) != 0 || request.ResponseFormat == nil || request.ToolChoice != "none" {
			t.Fatalf("expected synthesis request without tools: %#v", request)
		}
		last := request.Messages[len(request.Messages)-1]
		if last.Role != "user" || !strings.Contains(last.Content, "supplied observations") {
			t.Fatalf("synthesis instruction missing: %#v", last)
		}
		return AgentResponse{
			Message:  AgentMessage{Role: "assistant", Content: `{"answer":"Vault is running.","confidence":"high","uncertainty":[],"recommended_action":"Continue monitoring.","evidence_used":["list_workloads"]}`},
			Provider: "test", Model: "model", Attempts: 1, Usage: TokenUsage{InputTokens: 140, OutputTokens: 40, TotalTokens: 180},
		}, nil
	}
	toolCalls := 0
	toolStep := func(_ context.Context, ordinal int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		toolCalls++
		if ordinal != 1 || call.Function.Name != "list_workloads" {
			t.Fatalf("unexpected tool execution: ordinal=%d call=%#v", ordinal, call)
		}
		return completedTool(ToolResult{CallID: call.ID, Name: call.Function.Name, Content: `{"ok":true,"result":[{"kind":"Pod","resource":{"namespace":"security","name":"vault-0","phase":"Running"}}]}`}), nil
	}

	generation, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "is vault running?"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk, Summary: "is vault running?"}, testAgentState(defaultTestBudget()), modelStep, toolStep)
	if err != nil {
		t.Fatal(err)
	}
	if generation.Answer != "Vault is running." || generation.Confidence != "high" || toolCalls != 1 {
		t.Fatalf("unexpected generation: %#v toolCalls=%d", generation, toolCalls)
	}
	if generation.Budget.RoundsUsed != 3 || generation.Budget.ToolCallsUsed != 1 || generation.Budget.TotalTokens != 310 {
		t.Fatalf("unexpected budget: %#v", generation.Budget)
	}
	if len(generation.Evidence) != 1 || generation.ToolsUsed[0] != "list_workloads" {
		t.Fatalf("unexpected executed evidence: %#v tools=%#v", generation.Evidence, generation.ToolsUsed)
	}
}

func TestAgentLoopIncludesExplicitTargetInPrompt(t *testing.T) {
	service := &Service{agentProvider: "test", agentModel: "model"}
	modelStep := func(_ context.Context, _ int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		prompt := request.Messages[1].Content
		for _, want := range []string{"kind=Pod", "namespace=security", "name=vault-0", "container=vault"} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("target prompt missing %q: %s", want, prompt)
			}
		}
		return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"Current target state could not be observed.","confidence":"unknown","uncertainty":["No approved evidence tool was available for the target."],"recommended_action":"Use an approved read-only tool to inspect the target.","evidence_used":[]}`}, Usage: TokenUsage{TotalTokens: 1}}, nil
	}
	state := testAgentState(defaultTestBudget())
	state.Definitions = nil
	generation, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "check vault", Target: &Target{Kind: "Pod", Namespace: "security", Name: "vault-0", Container: "vault"}}, Decision{Action: "investigate"}, Evidence{Summary: "check vault"}, state, modelStep, nil)
	if err != nil {
		t.Fatal(err)
	}
	if generation.Answer != "Current target state could not be observed." {
		t.Fatalf("unexpected generation: %#v", generation)
	}
}

func TestAgentLoopRejectsDuplicateCallsWithoutReexecution(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}, agentProvider: "test", agentModel: "model"}
	round := 0
	modelStep := func(_ context.Context, _ int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		round++
		if round == 1 {
			function := ToolCallFunction{Name: "list_workloads", Arguments: `{}`}
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "one", Type: "function", Function: function}, {ID: "two", Type: "function", Function: function}}}, Usage: TokenUsage{TotalTokens: 10}}, nil
		}
		if round == 2 {
			if !strings.Contains(request.Messages[len(request.Messages)-1].Content, "duplicate tool call rejected") {
				t.Fatalf("duplicate rejection missing from conversation: %#v", request.Messages)
			}
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `not a final finding`}, Usage: TokenUsage{TotalTokens: 10}}, nil
		}
		if len(request.Tools) != 0 || request.ResponseFormat == nil {
			t.Fatalf("expected structured synthesis request: %#v", request)
		}
		return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"No workload detail rows were returned.","confidence":"medium","uncertainty":[],"recommended_action":"Refine the workload filter if further detail is needed.","evidence_used":["list_workloads"]}`}, Usage: TokenUsage{TotalTokens: 10}}, nil
	}
	executions := 0
	toolStep := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		executions++
		return completedTool(ToolResult{CallID: call.ID, Name: call.Function.Name, Content: `{"ok":true,"result":[]}`}), nil
	}
	generation, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "test"}, Decision{Action: "investigate"}, Evidence{Summary: "test"}, testAgentState(defaultTestBudget()), modelStep, toolStep)
	if err != nil {
		t.Fatal(err)
	}
	if executions != 1 || generation.Budget.ToolCallsUsed != 2 {
		t.Fatalf("executions=%d budget=%#v", executions, generation.Budget)
	}
}

func TestMemoryLimitRiskStartsWithUtilizationNotAbsoluteRanking(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}, agentProvider: "test", agentModel: "model"}
	state := testAgentState(defaultTestBudget())
	state.Definitions = []ToolDefinition{
		{Type: "function", Function: ToolFunction{Name: "get_resource_utilization", Parameters: map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{}}}},
		{Type: "function", Function: ToolFunction{Name: "rank_resource_usage", Parameters: map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{}}}},
	}
	model := func(_ context.Context, round int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		switch round {
		case 1:
			choice, ok := request.ToolChoice.(map[string]any)
			function, functionOK := choice["function"].(map[string]any)
			if !ok || !functionOK || function["name"] != "get_resource_utilization" || len(request.Tools) != 1 {
				t.Fatalf("memory-limit question did not force utilization tool: choice=%v tools=%v", request.ToolChoice, request.Tools)
			}
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "utilization", Type: "function", Function: ToolCallFunction{Name: "get_resource_utilization", Arguments: `{}`}}}}, Usage: TokenUsage{TotalTokens: 10}}, nil
		case 2:
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: "Collection complete."}, Usage: TokenUsage{TotalTokens: 10}}, nil
		default:
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"The highest returned container used memory equal to 82.5% of its configured limit.","confidence":"medium","uncertainty":["This is a point-in-time Metrics API sample."],"recommended_action":"Review the observed ratio against workload history before changing limits.","evidence_used":[]}`}, Usage: TokenUsage{TotalTokens: 10}}, nil
		}
	}
	var executions []string
	tool := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		executions = append(executions, call.Function.Name)
		return completedTool(ToolResult{CallID: call.ID, Name: call.Function.Name, Content: `{"ok":true,"result":{"memory_limit_risk":{"complete":true,"eligible_containers":1,"measured_containers":1,"returned_count":1,"items":[{"namespace":"apps","pod":"cache-0","container":"cache","utilization_pct":82.5}]}}}`}), nil
	}
	got, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "Which workloads have the highest memory-limit utilization?"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk, Summary: "memory limit risk"}, state, model, tool)
	if err != nil {
		t.Fatal(err)
	}
	if len(executions) != 1 || executions[0] != "get_resource_utilization" || got.Budget.Outcome != "answered" || !strings.Contains(got.Answer, "82.5%") {
		t.Fatalf("memory-limit investigation used wrong evidence path: executions=%v generation=%+v", executions, got)
	}
}

func TestRestartInvestigationDoesNotRelaxRepeatedFilter(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}, agentProvider: "test", agentModel: "model"}
	state := testAgentState(defaultTestBudget())
	state.Definitions[0].Function.Parameters = map[string]any{
		"type": "object", "additionalProperties": false,
		"properties": map[string]any{
			"namespace": map[string]any{"type": "string"}, "kind": map[string]any{"type": "string"},
			"label_selector": map[string]any{"type": "string"}, "name_contains": map[string]any{"type": "string"},
			"pod_status": map[string]any{"type": "string"}, "min_restarts": map[string]any{"type": "integer"},
			"restart_window_seconds": map[string]any{"type": "integer"}, "include_items": map[string]any{"type": "boolean"},
			"limit": map[string]any{"type": "integer"}, "max_bytes": map[string]any{"type": "integer"},
		},
		"required": []string{"namespace", "kind", "label_selector", "name_contains", "pod_status", "min_restarts", "restart_window_seconds", "include_items", "limit", "max_bytes"},
	}
	first := `{"namespace":"","kind":"pod","label_selector":"","name_contains":"","pod_status":"restarting","min_restarts":2,"restart_window_seconds":600,"include_items":true,"limit":100,"max_bytes":4096}`
	lowered := strings.Replace(first, `"min_restarts":2`, `"min_restarts":1`, 1)
	var executions int
	model := func(_ context.Context, round int, _ time.Duration, _ AgentRequest) (AgentResponse, error) {
		switch round {
		case 1:
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "recent-2", Type: "function", Function: ToolCallFunction{Name: "list_workloads", Arguments: first}}}}, Usage: TokenUsage{TotalTokens: 10}}, nil
		case 2:
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "recent-1", Type: "function", Function: ToolCallFunction{Name: "list_workloads", Arguments: lowered}}}}, Usage: TokenUsage{TotalTokens: 10}}, nil
		default:
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"No Pods matched the requested recent-restart filter. No cause could be assessed.","confidence":"unknown","uncertainty":["No matching Pod was available for cause analysis."],"recommended_action":"Use historical counter deltas for an exact interval count.","evidence_used":[]}`}, Usage: TokenUsage{TotalTokens: 10}}, nil
		}
	}
	tool := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		executions++
		return completedTool(ToolResult{CallID: call.ID, Name: call.Function.Name, Content: `{"ok":true,"result":{"matched_count":0,"returned_count":0,"count_complete":true,"items":[]}}`}), nil
	}
	got, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "Which workloads had repeated container restarts and what might cause them?"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk, Summary: "restart investigation"}, state, model, tool)
	if err != nil {
		t.Fatal(err)
	}
	if executions != 1 || got.Budget.ToolCallsUsed != 2 || got.Budget.Outcome != "answered" || !strings.Contains(got.Answer, "No Pods matched") {
		t.Fatalf("restart filter was relaxed or findings were not scoped: executions=%d generation=%+v", executions, got)
	}
	if len(got.Evidence) != 2 || !strings.Contains(string(got.Evidence[0].ToolArguments), `"restart_window_seconds":600`) || !strings.Contains(string(got.Evidence[0].ToolArguments), `"min_restarts":2`) || !strings.Contains(got.Evidence[1].Summary, "do not lower the cumulative threshold") {
		t.Fatalf("restart filter evidence context lost: %+v", got.Evidence)
	}
}

func TestAgentLoopRejectsUnapprovedToolBeforeExecutor(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}, agentProvider: "test", agentModel: "model"}
	round := 0
	modelStep := func(_ context.Context, _ int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		round++
		if round == 1 {
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "unsafe", Type: "function", Function: ToolCallFunction{Name: "exec", Arguments: `{}`}}}}, Usage: TokenUsage{TotalTokens: 1}}, nil
		}
		if round == 2 && !strings.Contains(request.Messages[len(request.Messages)-1].Content, "unapproved tool rejected") {
			t.Fatalf("unsafe rejection missing: %#v", request.Messages)
		}
		if round == 3 {
			if request.ToolChoice != "required" || request.ResponseFormat != nil || len(request.Tools) != 1 || request.Tools[0].Function.Name != "list_workloads" {
				t.Fatalf("recovery must require only approved tools: %#v", request)
			}
		}
		if round > 3 {
			t.Fatalf("unexpected retry after collection-only recovery: %d", round)
		}
		return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"rejected","confidence":"high","uncertainty":[],"recommended_action":"none","evidence_used":[]}`}, Usage: TokenUsage{TotalTokens: 1}}, nil
	}
	toolStep := func(context.Context, int, time.Duration, ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		t.Fatal("unapproved tool reached executor")
		return nil, nil
	}
	generation, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "run exec"}, Decision{Action: "investigate"}, Evidence{Summary: "run exec"}, testAgentState(defaultTestBudget()), modelStep, toolStep)
	if err != nil {
		t.Fatal(err)
	}
	if generation.Budget.ToolCallsUsed != 1 || len(generation.ToolsUsed) != 0 || len(generation.AttemptedTools) != 0 || generation.Budget.StopReason != "evidence_collection_not_started" || generation.Budget.RoundsUsed != 3 || generation.Budget.ValidationFailures != 1 || generation.Budget.Outcome != "inconclusive" {
		t.Fatalf("unexpected generation: %#v", generation)
	}
	if len(generation.Evidence) != 1 || generation.Evidence[0].Source != "tool.exec" || generation.Evidence[0].Outcome != EvidenceExecutionError || !strings.Contains(generation.Evidence[0].Summary, "unapproved tool rejected") {
		t.Fatalf("unapproved tool rejection was not retained as failed evidence: %#v", generation.Evidence)
	}
}

func TestAgentLoopLaunchesToolsUpToConcurrencyCap(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}, agentProvider: "test", agentModel: "model"}
	round := 0
	modelStep := func(_ context.Context, _ int, _ time.Duration, _ AgentRequest) (AgentResponse, error) {
		round++
		if round == 1 {
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{
				{ID: "one", Type: "function", Function: ToolCallFunction{Name: "first", Arguments: `{}`}},
				{ID: "two", Type: "function", Function: ToolCallFunction{Name: "second", Arguments: `{}`}},
			}}, Usage: TokenUsage{TotalTokens: 1}}, nil
		}
		return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"done","confidence":"high","uncertainty":[],"recommended_action":"none","evidence_used":["first","second"]}`}, Usage: TokenUsage{TotalTokens: 1}}, nil
	}
	launched := make(chan chan dbos.StepOutcome[ToolResult], 2)
	toolStep := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		ch := make(chan dbos.StepOutcome[ToolResult], 1)
		launched <- ch
		return ch, nil
	}
	type result struct {
		generation Generation
		err        error
	}
	done := make(chan result, 1)
	state := testAgentState(defaultTestBudget())
	state.Definitions = []ToolDefinition{
		{Type: "function", Function: ToolFunction{Name: "first"}},
		{Type: "function", Function: ToolFunction{Name: "second"}},
	}
	go func() {
		generation, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "test"}, Decision{Action: "investigate"}, Evidence{Summary: "test"}, state, modelStep, toolStep)
		done <- result{generation: generation, err: err}
	}()

	first := <-launched
	second := <-launched
	first <- dbos.StepOutcome[ToolResult]{Result: ToolResult{CallID: "one", Name: "first", Content: `{"ok":true}`}}
	second <- dbos.StepOutcome[ToolResult]{Result: ToolResult{CallID: "two", Name: "second", Content: `{"ok":true}`}}
	close(first)
	close(second)
	out := <-done
	if out.err != nil {
		t.Fatal(out.err)
	}
	if out.generation.Budget.ToolCallsUsed != 2 || len(out.generation.ToolsUsed) != 2 {
		t.Fatalf("unexpected generation: %#v", out.generation)
	}
}

func TestAgentLoopReservesTokensForSynthesis(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}, agentProvider: "test", agentModel: "model"}
	state := testAgentState(defaultTestBudget())
	initial := AgentRequest{Messages: []AgentMessage{{Role: "system", Content: agentSystemPrompt()}, {Role: "user", Content: agentUserPrompt(Request{Question: "inspect"}, Decision{Action: "investigate"}, Evidence{Summary: "inspect"})}}, Tools: state.Definitions, ToolChoice: "auto"}
	state.Budget.MaxTokens = estimateRequestTokens(initial) + synthesisTokenReserve + 300
	calls := 0
	modelStep := func(_ context.Context, _ int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		calls++
		if calls == 1 {
			if len(request.Tools) == 0 || request.MaxOutputTokens <= 0 {
				t.Fatalf("expected bounded evidence call: %#v", request)
			}
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "one", Type: "function", Function: ToolCallFunction{Name: "list_workloads", Arguments: `{}`}}}}, Usage: TokenUsage{TotalTokens: 1}}, nil
		}
		if len(request.Tools) != 0 || request.ToolChoice != "none" || !strings.Contains(request.Messages[len(request.Messages)-1].Content, "token budget") {
			t.Fatalf("expected forced final synthesis after reserve reached: %#v", request)
		}
		return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"The workload status is Running.","confidence":"medium","uncertainty":[],"recommended_action":"Continue monitoring.","evidence_used":["list_workloads"]}`}, Usage: TokenUsage{TotalTokens: 1}}, nil
	}
	toolStep := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		return completedTool(ToolResult{CallID: call.ID, Name: call.Function.Name, Content: `{"ok":true,"result":{"status":"running"}}`}), nil
	}
	generation, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "inspect"}, Decision{Action: "investigate"}, Evidence{Summary: "inspect"}, state, modelStep, toolStep)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || generation.Budget.Outcome != "answered" {
		t.Fatalf("expected completed synthesis within budget, calls=%d result=%#v", calls, generation)
	}
}

func TestEstimateRequestTokensMarshalFailureFailsClosed(t *testing.T) {
	estimate := estimateRequestTokens(AgentRequest{Tools: []ToolDefinition{{Function: ToolFunction{Parameters: map[string]any{"invalid": func() {}}}}}})
	if estimate < int(^uint(0)>>1)/2 || estimate+synthesisTokenReserve <= estimate {
		t.Fatalf("marshal failure estimate must fail budget checks without overflow: %d", estimate)
	}
}

func TestEstimateRequestTokensIncludesMessagesAndTools(t *testing.T) {
	base := AgentRequest{Messages: []AgentMessage{{Role: "user", Content: "short"}}}
	withEvidence := base
	withEvidence.Messages = []AgentMessage{{Role: "user", Content: strings.Repeat("evidence ", 100)}}
	withTools := base
	withTools.Tools = []ToolDefinition{{Type: "function", Function: ToolFunction{Name: "large-tool", Description: strings.Repeat("schema ", 100)}}}
	if estimateRequestTokens(withEvidence) <= estimateRequestTokens(base) || estimateRequestTokens(withTools) <= estimateRequestTokens(base) {
		t.Fatal("request estimate must account for evidence and tool schemas")
	}
}

func TestAgentLoopSynthesizesAfterToolBudgetExhausted(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}, agentProvider: "test", agentModel: "model"}
	budget := defaultTestBudget()
	budget.MaxRounds = 3
	budget.MaxToolCalls = 1
	round := 0
	modelStep := func(_ context.Context, _ int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		round++
		if round == 1 {
			if len(request.Tools) != 1 || request.ToolChoice != "auto" {
				t.Fatalf("first round must allow tools: %#v", request)
			}
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{
				{ID: "one", Type: "function", Function: ToolCallFunction{Name: "list_workloads", Arguments: `{}`}},
				{ID: "two", Type: "function", Function: ToolCallFunction{Name: "list_workloads", Arguments: `{"namespace":"apps"}`}},
			}}, Usage: TokenUsage{TotalTokens: 10}}, nil
		}
		if len(request.Tools) != 0 || request.ToolChoice != "none" {
			t.Fatalf("synthesis round must disable tools: %#v", request)
		}
		joined := ""
		for _, message := range request.Messages {
			joined += message.Content + "\n"
		}
		if !strings.Contains(joined, "tool call budget exhausted") || !strings.Contains(joined, "Tool execution is finished") {
			t.Fatalf("synthesis context missing budget evidence: %s", joined)
		}
		return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"One workload matched the bounded query.","confidence":"low","uncertainty":["Additional workloads were not inspected."],"recommended_action":"Review remaining workloads manually.","evidence_used":["list_workloads"]}`}, Usage: TokenUsage{TotalTokens: 20}}, nil
	}
	executions := 0
	toolStep := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		executions++
		return completedTool(ToolResult{CallID: call.ID, Name: call.Function.Name, Content: `{"ok":true,"result":{"matched_count":1,"returned_count":1,"count_complete":true,"items":[{"name":"api-0"}]}}`}), nil
	}
	generation, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "inspect apps"}, Decision{Action: "investigate"}, Evidence{Summary: "inspect apps"}, testAgentState(budget), modelStep, toolStep)
	if err != nil {
		t.Fatal(err)
	}
	if executions != 1 || generation.Answer != "One workload matched the bounded query." {
		t.Fatalf("executions=%d generation=%#v", executions, generation)
	}
	if generation.Budget.ToolCallsUsed != 1 || generation.Budget.RoundsUsed != 2 || generation.Budget.StopReason != "" {
		t.Fatalf("unexpected budget: %#v", generation.Budget)
	}
}

func TestAgentLoopReservesLastRoundForSynthesis(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}, agentProvider: "test", agentModel: "model"}
	budget := defaultTestBudget()
	budget.MaxRounds = 1
	modelStep := func(_ context.Context, _ int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		if len(request.Tools) != 0 || request.ToolChoice != "none" {
			t.Fatalf("last round must be synthesis-only: %#v", request)
		}
		return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"No tools were run.","confidence":"unknown","uncertainty":["No evidence tools were available within the round budget."],"recommended_action":"Increase rounds if tool evidence is required.","evidence_used":[]}`}, Usage: TokenUsage{TotalTokens: 10}}, nil
	}
	generation, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "test"}, Decision{Action: "investigate"}, Evidence{Summary: "test"}, testAgentState(budget), modelStep, nil)
	if err != nil {
		t.Fatal(err)
	}
	if generation.Budget.StopReason != "round_limit" || generation.Budget.ValidationFailures != 1 {
		t.Fatalf("unexpected generation: %#v", generation)
	}
}

func TestAgentLoopRejectsToolCallsDuringSynthesisRound(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}, agentProvider: "test", agentModel: "model"}
	budget := defaultTestBudget()
	budget.MaxRounds = 1
	modelStep := func(_ context.Context, _ int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		if len(request.Tools) != 0 || request.ToolChoice != "none" {
			t.Fatalf("last round must be synthesis-only: %#v", request)
		}
		return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{
			ID: "ignored-choice", Type: "function", Function: ToolCallFunction{Name: "list_workloads", Arguments: `{}`},
		}}}, Usage: TokenUsage{TotalTokens: 10}}, nil
	}
	generation, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "test"}, Decision{Action: "investigate"}, Evidence{Summary: "test"}, testAgentState(budget), modelStep, nil)
	if err != nil {
		t.Fatal(err)
	}
	if generation.Budget.StopReason != "tool_call_after_tools_disabled" || generation.Budget.ToolCallsUsed != 0 {
		t.Fatalf("unexpected generation: %#v", generation)
	}
}

func TestAgentLoopUsesAutomaticToolChoiceOnFirstRound(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}, agentProvider: "test", agentModel: "model"}
	modelStep := func(_ context.Context, round int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		if round == 1 {
			if request.ToolChoice != "auto" || len(request.Tools) != 1 {
				t.Fatalf("unexpected initial tool choice: %+v", request)
			}
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "pods", Type: "function", Function: ToolCallFunction{Name: "list_workloads", Arguments: `{}`}}}}, FinishReason: "tool_calls", Usage: TokenUsage{TotalTokens: 10}}, nil
		}
		return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"Two NERV Pods are running.","confidence":"high","uncertainty":[],"recommended_action":"Continue monitoring.","evidence_used":["list_workloads"]}`}, FinishReason: "stop", Usage: TokenUsage{TotalTokens: 10}}, nil
	}
	toolStep := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		return completedTool(ToolResult{CallID: call.ID, Name: call.Function.Name, Content: `{"ok":true,"result":{"matched_count":2,"count_complete":true}}`}), nil
	}
	state := testAgentState(defaultTestBudget())
	generation, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "How many nerv pods are running?"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk, Summary: "count nerv pods"}, state, modelStep, toolStep)
	if err != nil {
		t.Fatal(err)
	}
	if generation.Answer != "Two NERV Pods are running." {
		t.Fatalf("unexpected generation: %#v", generation)
	}
}

func TestAgentLoopStillRejectsUnobservedResourceWithoutModelProvenance(t *testing.T) {
	service := &Service{agentProvider: "test", agentModel: "model"}
	rounds := 0
	modelStep := func(_ context.Context, _ int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		rounds++
		if rounds == 1 {
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"Pod 'apps/fake' failed.","confidence":"high","uncertainty":[],"recommended_action":"Restart it.","evidence_used":["get_cluster_health"]}`}, FinishReason: "stop", Usage: TokenUsage{TotalTokens: 10}}, nil
		}
		if !strings.Contains(request.Messages[len(request.Messages)-1].Content, "unobserved resource") {
			t.Fatalf("grounding rejection missing: %#v", request.Messages)
		}
		return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"Current cluster evidence could not be collected.","confidence":"unknown","uncertainty":["Current state was not observed."],"recommended_action":"Run an approved Kubernetes tool.","evidence_used":[]}`}, FinishReason: "stop", Usage: TokenUsage{TotalTokens: 10}}, nil
	}
	state := testAgentState(defaultTestBudget())
	state.Definitions = nil
	generation, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "test"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk, Summary: "test"}, state, modelStep, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rounds != 2 || generation.Confidence != "unknown" || generation.Budget.ValidationFailures != 1 {
		t.Fatalf("rounds=%d generation=%#v", rounds, generation)
	}
}

func TestAgentLoopRetriesDecisionGatewayRejectedFinding(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}, agentProvider: "test", agentModel: "model"}
	modelCalls := 0
	modelStep := func(_ context.Context, _ int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		modelCalls++
		switch modelCalls {
		case 1:
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "pods", Type: "function", Function: ToolCallFunction{Name: "list_workloads", Arguments: `{}`}}}}, Usage: TokenUsage{TotalTokens: 10}}, nil
		case 2:
			if len(request.Tools) == 0 || request.ResponseFormat != nil {
				t.Fatalf("expected collection phase without synthesis schema: %+v", request)
			}
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: "Collection complete."}, Usage: TokenUsage{TotalTokens: 10}}, nil
		case 3:
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"The Pod is Running and Ready.","confidence":"medium","uncertainty":[],"recommended_action":"Monitor it.","evidence_used":["list_workloads"]}`}, Usage: TokenUsage{TotalTokens: 10}}, nil
		default:
			if !strings.Contains(request.Messages[len(request.Messages)-1].Content, "does not directly answer") {
				t.Fatalf("quality feedback missing: %#v", request.Messages)
			}
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"The inspected Pod is Running and Ready.","confidence":"high","uncertainty":[],"recommended_action":"No immediate action; continue monitoring.","evidence_used":["list_workloads"]}`}, Usage: TokenUsage{TotalTokens: 10}}, nil
		}
	}
	toolStep := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		return completedTool(ToolResult{CallID: call.ID, Name: call.Function.Name, Content: `{"ok":true,"result":[{"namespace":"apps","name":"n8n-0","phase":"Running","ready":true}]}`}), nil
	}
	reviews := 0
	reviewStep := func(_ context.Context, _ int, _ QualityCandidate) (QualityReview, error) {
		reviews++
		if reviews == 1 {
			return QualityReview{Accepted: false, Feedback: "Candidate does not directly answer the incident question.", Provider: "laya", RequestID: "review-1"}, nil
		}
		return QualityReview{Accepted: true, Provider: "laya", RequestID: "review-2"}, nil
	}
	generation, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "Is the n8n pod healthy?"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAlert, Summary: "pod alert"}, testAgentState(defaultTestBudget()), modelStep, toolStep, reviewStep)
	if err != nil {
		t.Fatal(err)
	}
	if generation.Answer != "The inspected Pod is Running and Ready." || reviews != 2 {
		t.Fatalf("reviews=%d generation=%#v", reviews, generation)
	}
	if generation.Budget.QualityReviews != 2 || generation.Budget.QualityRejections != 1 || generation.Budget.QualityRequestID != "review-2" {
		t.Fatalf("unexpected quality budget: %#v", generation.Budget)
	}
}

func TestAgentLoopRetriesTruncatedModelResponse(t *testing.T) {
	service := &Service{agentProvider: "test", agentModel: "model"}
	rounds := 0
	modelStep := func(_ context.Context, _ int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		rounds++
		if rounds == 1 {
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"Developing issues:`}, FinishReason: "length", Usage: TokenUsage{TotalTokens: 10}}, nil
		}
		if !strings.Contains(request.Messages[len(request.Messages)-1].Content, "truncated") {
			t.Fatalf("truncation retry instruction missing: %#v", request.Messages)
		}
		if request.MaxOutputTokens != 4096 {
			t.Fatalf("retry output limit = %d", request.MaxOutputTokens)
		}
		return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"Current risks could not be established.","confidence":"unknown","uncertainty":["No tools were executed."],"recommended_action":"Collect cluster health evidence.","evidence_used":[]}`}, FinishReason: "stop", Usage: TokenUsage{TotalTokens: 10}}, nil
	}
	state := testAgentState(defaultTestBudget())
	state.Definitions = nil
	generation, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "test"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk, Summary: "test"}, state, modelStep, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rounds != 2 || generation.Budget.ModelFinishReason != "stop" || generation.Budget.OutputTruncations != 1 {
		t.Fatalf("rounds=%d generation=%#v", rounds, generation)
	}
}

func TestAgentLoopRetainsDurableModelFailureDetails(t *testing.T) {
	service := &Service{agentProvider: "test", agentModel: "model"}
	failure := &AgentModelFailure{Category: "provider_validation", HTTPStatus: 400, RequestID: "req-123", Phase: "provider_request", OutputLimit: 2048, ToolChoicePresent: true, ResponseFormatPresent: true, Attempt: 2}
	modelStep := func(context.Context, int, time.Duration, AgentRequest) (AgentResponse, error) {
		return AgentResponse{Failure: failure}, nil
	}
	generation, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "test"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk, Summary: "test"}, testAgentState(defaultTestBudget()), modelStep, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := generation.Budget.ModelFailure
	if generation.Budget.StopReason != "model_error" || generation.Budget.ModelAttempts != 2 || got == nil || got.Category != failure.Category || got.HTTPStatus != 400 || got.RequestID != failure.RequestID || got.Attempt != 2 {
		t.Fatalf("failure diagnostics not retained: %#v", generation.Budget)
	}
	encoded, err := json.Marshal(generation.Budget)
	if err != nil {
		t.Fatal(err)
	}
	var recovered BudgetMetadata
	if err := json.Unmarshal(encoded, &recovered); err != nil {
		t.Fatal(err)
	}
	if recovered.ModelFailure == nil || recovered.ModelFailure.Category != "provider_validation" || recovered.ModelFailure.RequestID != "req-123" {
		t.Fatalf("durable diagnostics did not survive JSON recovery: %s", encoded)
	}
}

func TestAgentLoopStopsWhenFinalRoundIsTruncated(t *testing.T) {
	service := &Service{agentProvider: "test", agentModel: "model"}
	budget := defaultTestBudget()
	budget.MaxRounds = 1
	modelStep := func(context.Context, int, time.Duration, AgentRequest) (AgentResponse, error) {
		return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"Issues:`}, FinishReason: "length", Usage: TokenUsage{TotalTokens: 10}}, nil
	}
	generation, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "test"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk, Summary: "test"}, testAgentState(budget), modelStep, nil)
	if err != nil {
		t.Fatal(err)
	}
	if generation.Budget.StopReason != "model_output_limit" || generation.Budget.ModelFinishReason != "length" || generation.Budget.OutputTruncations != 1 {
		t.Fatalf("unexpected generation: %#v", generation)
	}
}

func TestAgentLoopStopsAtBudgets(t *testing.T) {
	tests := []struct {
		name       string
		budget     AgentBudget
		startedAt  time.Time
		response   AgentResponse
		stopReason string
	}{
		{name: "tokens", budget: func() AgentBudget { b := defaultTestBudget(); b.MaxTokens = 10; return b }(), response: AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"done","confidence":"high","uncertainty":[],"recommended_action":"none","evidence_used":[]}`}, Usage: TokenUsage{TotalTokens: 11}}, stopReason: "token_limit"},
		{name: "cost", budget: func() AgentBudget {
			b := defaultTestBudget()
			b.MaxCostUSD = 0.000001
			b.InputPricePerM = 10
			b.OutputPricePerM = 10
			return b
		}(), response: AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"done","confidence":"high","uncertainty":[],"recommended_action":"none","evidence_used":[]}`}, Usage: TokenUsage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2}}, stopReason: "cost_limit"},
		{name: "rounds", budget: func() AgentBudget { b := defaultTestBudget(); b.MaxRounds = 1; return b }(), response: AgentResponse{Message: AgentMessage{Role: "assistant", Content: `not-json`}, Usage: TokenUsage{TotalTokens: 1}}, stopReason: "round_limit"},
		{name: "missing token usage", budget: defaultTestBudget(), response: AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"done","confidence":"high","uncertainty":[],"recommended_action":"none","evidence_used":[]}`}}, stopReason: "token_usage_unavailable"},
		{name: "time", budget: defaultTestBudget(), startedAt: time.Now().Add(-2 * time.Minute), stopReason: "time_limit"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := &Service{tools: markerToolExecutor{}, agentProvider: "test", agentModel: "model"}
			modelCalls := 0
			modelStep := func(context.Context, int, time.Duration, AgentRequest) (AgentResponse, error) {
				modelCalls++
				return tt.response, nil
			}
			toolStep := func(context.Context, int, time.Duration, ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
				t.Fatal("tool must not execute after budget boundary")
				return nil, nil
			}
			state := testAgentState(tt.budget)
			if !tt.startedAt.IsZero() {
				state.StartedAt = tt.startedAt
			}
			generation, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "test"}, Decision{Action: "investigate"}, Evidence{Summary: "test"}, state, modelStep, toolStep)
			if err != nil {
				t.Fatal(err)
			}
			if generation.Budget.StopReason != tt.stopReason {
				t.Fatalf("stop reason=%q, want %q", generation.Budget.StopReason, tt.stopReason)
			}
			if tt.stopReason == "time_limit" && modelCalls != 0 {
				t.Fatalf("model called %d times after time budget", modelCalls)
			}
		})
	}
}

func TestAgentLoopRecommendationDoesNotForceAdditionalTool(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}, agentProvider: "test", agentModel: "model"}
	state := testAgentState(defaultTestBudget())
	state.Definitions = append(state.Definitions, ToolDefinition{Type: "function", Function: ToolFunction{Name: "get_resource_utilization"}})
	modelStep := func(_ context.Context, round int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		switch round {
		case 1:
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "one", Type: "function", Function: ToolCallFunction{Name: "list_workloads", Arguments: "{}"}}}}, Usage: TokenUsage{TotalTokens: 10}}, nil
		case 2:
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: "Collection complete."}, Usage: TokenUsage{TotalTokens: 10}}, nil
		case 3:
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"Four workload records were observed.","confidence":"medium","uncertainty":[],"recommended_action":"Use get_resource_utilization.","evidence_used":["list_workloads"]}`}, Usage: TokenUsage{TotalTokens: 10}}, nil
		default:
			t.Fatal("model called beyond budget")
			return AgentResponse{}, nil
		}
	}
	toolStep := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		return completedTool(ToolResult{CallID: call.ID, Name: call.Function.Name, Content: `{"ok":true,"result":{"matched_count":4,"count_complete":true,"returned_count":1,"items":[{"namespace":"apps","name":"api"}]}}`}), nil
	}
	generation, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "inspect apps"}, Decision{Action: "investigate"}, Evidence{Summary: "inspect apps"}, state, modelStep, toolStep)
	if err != nil {
		t.Fatal(err)
	}
	if generation.Budget.StopReason != "" || generation.Budget.Outcome != "answered" || generation.Budget.ToolCallsUsed != 1 || generation.Budget.ValidationFailures != 0 {
		t.Fatalf("wrong stop: %+v", generation)
	}
	if generation.Answer != "Four workload records were observed." || !strings.Contains(generation.RecommendedAction, "get_resource_utilization") {
		t.Fatalf("valid conditional recommendation lost: %+v", generation)
	}
}

func TestCompactSynthesisDropsToolSchemasAndRetainsWholeRecords(t *testing.T) {
	evidence := []Evidence{
		{Source: "tool.list_workloads", Outcome: EvidenceSuccess, Summary: `{"ok":true,"result":{"matched_count":2}}`},
		{Source: "tool.get_pod_logs", Outcome: EvidencePartial, Summary: strings.Repeat("x", 12000)},
	}
	request, included, tools, ordinals := compactSynthesisRequest(Request{Question: "inspect"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk}, evidence, 1800)
	if len(request.Tools) != 0 || request.ToolChoice != "none" || len(included) != 1 || len(tools) != 1 || tools[0] != "list_workloads" || len(ordinals) != 1 || ordinals[0] != 1 || !strings.Contains(request.Messages[len(request.Messages)-1].Content, "1 retained records were omitted") {
		t.Fatalf("bad compact synthesis: %+v %+v %+v", request, included, tools)
	}
}

func TestCompactSynthesisRejectsOmittedEvidenceCitations(t *testing.T) {
	evidence := []Evidence{
		{Source: "tool.list_workloads", Outcome: EvidenceSuccess, Summary: `{"ok":true,"result":{"matched_count":2}}`},
		{Source: "tool.get_pod_logs", Outcome: EvidenceSuccess, Summary: strings.Repeat("x", 12000)},
	}
	_, included, tools, _ := compactSynthesisRequest(Request{Question: "inspect"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk}, evidence, 1800)
	if len(included) != 1 || len(tools) != 1 {
		t.Fatalf("unexpected visible evidence: %+v %+v", included, tools)
	}
	if err := validateEvidenceReferences([]string{"list_workloads", "get_pod_logs"}, tools, SourceHTTPAsk); err == nil {
		t.Fatal("citation of omitted tool evidence accepted")
	}
	if err := validateEvidenceReferences([]string{"tool.list_workloads"}, tools, SourceHTTPAsk); err != nil {
		t.Fatalf("valid citation rejected: %v", err)
	}
}

func TestRetainedObservationsSkipMalformedOrAbsentResult(t *testing.T) {
	for _, raw := range []string{"not-json", "{}", `{"ok":true}`, `{"ok":true,"result":null}`, `{"ok":false,"result":{"matched_count":999}}`} {
		if got := renderRetainedObservations([]Evidence{{Source: "tool.list_workloads", Outcome: EvidenceSuccess, Summary: raw}}); got != "" {
			t.Fatalf("invalid result became an observation: %s", got)
		}
	}
}

func TestAgentLoopPreservesLocallyValidatedCandidateOnOptionalReviewError(t *testing.T) {
	for _, tc := range []struct {
		name, source             string
		required, priorRejection bool
		wantStop                 string
	}{
		{"operator", SourceHTTPAsk, false, false, "advisory_review_unavailable"},
		{"cli", SourceCLI, false, false, "advisory_review_unavailable"},
		{"required", SourceHTTPAsk, true, false, "quality_review_error"},
		{"previously rejected", SourceHTTPAsk, false, true, "quality_review_error"},
		{"alert", SourceHTTPAlert, false, false, "quality_review_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := &Service{tools: markerToolExecutor{}, agentProvider: "test", agentModel: "model"}
			state := testAgentState(defaultTestBudget())
			state.Definitions[0].Function.Name = "list_warning_events"
			modelStep := func(_ context.Context, round int, _ time.Duration, _ AgentRequest) (AgentResponse, error) {
				if round == 1 {
					return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "events", Type: "function", Function: ToolCallFunction{Name: "list_warning_events", Arguments: "{}"}}}}, Usage: TokenUsage{TotalTokens: 10}}, nil
				}
				if round == 2 {
					return AgentResponse{Message: AgentMessage{Role: "assistant", Content: "Collection complete."}, Usage: TokenUsage{TotalTokens: 10}}, nil
				}
				answer := `{"answer":"No retained warning event records were found in the current scan.","confidence":"medium","uncertainty":["Earlier warning events were not supplied."],"recommended_action":"Provide the earlier event records for advice.","evidence_used":["list_warning_events"]}`
				if round >= 4 {
					answer = `{"answer":"The current scan found no retained warning event records; the earlier records are unavailable.","confidence":"medium","uncertainty":["The previous warning details are unknown."],"recommended_action":"Provide the original event records.","evidence_used":["list_warning_events"]}`
				}
				return AgentResponse{Message: AgentMessage{Role: "assistant", Content: answer}, Usage: TokenUsage{TotalTokens: 10}}, nil
			}
			toolStep := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
				return completedTool(ToolResult{CallID: call.ID, Name: call.Function.Name, Content: `{"ok":true,"result":{"matched_count":0,"returned_count":0,"count_complete":true,"truncated":false,"items":[]}}`}), nil
			}
			reviews := 0
			reviewStep := func(_ context.Context, _ int, _ QualityCandidate) (QualityReview, error) {
				reviews++
				if tc.priorRejection && reviews == 1 {
					return QualityReview{Accepted: false, Gap: "weak_action", Feedback: "Clarify the evidence gap."}, nil
				}
				return QualityReview{}, context.DeadlineExceeded
			}
			got, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "what do you suggest we do to those 3 warning events?", Source: tc.source}, Decision{Action: "investigate", ReviewRequired: tc.required}, Evidence{Source: tc.source, Summary: "operator question"}, state, modelStep, toolStep, reviewStep)
			if err != nil || got.Budget.StopReason != tc.wantStop || got.Budget.QualityReviewFailures != 1 || len(got.Evidence) != 1 || got.Budget.ToolCallsUsed != 1 {
				t.Fatalf("unexpected review failure handling: %+v err=%v", got, err)
			}
			if tc.wantStop == "advisory_review_unavailable" {
				if got.Budget.Outcome != "inconclusive" || got.Budget.QualityReviews != 0 || got.Confidence != "low" || !strings.Contains(got.Answer, "No retained warning event records") || !strings.Contains(got.RecommendedAction, "earlier event records") || !strings.Contains(strings.Join(got.Uncertainty, " "), "has not been externally reviewed") {
					t.Fatalf("locally validated candidate was lost or overstated: %+v", got)
				}
			} else if got.Budget.Outcome != "execution_failed" || strings.Contains(got.Answer, "No retained warning event records were found") {
				t.Fatalf("required or rejected review was bypassed: %+v", got)
			}
		})
	}
}

func TestAgentLoopIncludesClassificationInTokenBudget(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}}
	state := testAgentState(defaultTestBudget())
	state.Classification = QueryClassification{Usage: TokenUsage{InputTokens: 20, OutputTokens: 10, TotalTokens: 30}, Attempts: 1}
	state.Budget.MaxTokens = 30
	modelStep := func(context.Context, int, time.Duration, AgentRequest) (AgentResponse, error) {
		t.Fatal("fallback model must not run after classifier exhausted budget")
		return AgentResponse{}, nil
	}
	got, err := service.runAgentLoopWithSteps(context.Background(), Request{Source: SourceHTTPAsk, Question: "inspect"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk}, state, modelStep, nil)
	if err != nil || got.Budget.StopReason != "token_limit" || got.Budget.TotalTokens != 30 || got.Budget.InputTokens != 20 || got.Budget.OutputTokens != 10 || got.Budget.ModelAttempts != 1 {
		t.Fatalf("classifier usage missing from fallback budget: %+v err=%v", got, err)
	}
}

func TestAgentLoopAnswersSuppliedClickHouseWarningsWithoutLiveTools(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}, agentProvider: "test", agentModel: "model"}
	state := testAgentState(defaultTestBudget())
	state.Classification = QueryClassification{Intent: QueryIntentAdvisory, Recognized: true, Usage: TokenUsage{TotalTokens: 300}, Attempts: 1}
	req := Request{Source: SourceHTTPAsk, Question: "What should I do about ClickHouse warnings involving a mismatch between the process user and data directory owner, disabled rseq, and disabled Linux delay accounting?"}
	modelStep := func(_ context.Context, round int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		if round != 1 || len(request.Tools) != 0 || request.ToolChoice != "none" || !strings.Contains(request.Messages[0].Content, "no live tools") {
			t.Fatalf("advice used live-tool planning: %+v", request)
		}
		format := request.ResponseFormat.(map[string]any)["json_schema"].(map[string]any)["schema"].(map[string]any)
		properties := format["properties"].(map[string]any)
		if len(properties) != 3 || properties["confidence"] != nil || properties["evidence_used"] != nil {
			t.Fatalf("advisory asks model for server-owned metadata: %+v", properties)
		}
		// Regression: a provider returning the literal label that previously
		// caused round_limit must not discard otherwise valid advisory text.
		return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"If the reported owner mismatch is present, check the effective process UID/GID, volume ownership and security context before changing permissions. Disabled rseq is a performance optimization warning; disabled delay accounting limits I/O wait metrics. Neither alone proves an outage;","confidence":"medium","uncertainty":["Current state not verified."],"recommended_action":"Prioritize read-only ownership checks; change kernel settings only if the performance or telemetry benefit justifies it.","evidence_used":["operator trigger"]}`}, Usage: TokenUsage{TotalTokens: 400}}, nil
	}
	reviewer := func(context.Context, int, QualityCandidate) (QualityReview, error) {
		t.Fatal("optional reviewer should not review unverified advice")
		return QualityReview{}, nil
	}
	got, err := service.runAgentLoopWithSteps(context.Background(), req, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk, Summary: req.Question}, state, modelStep, nil, reviewer)
	if err != nil || got.Budget.ExecutionMode != "advisory" || got.Budget.StopReason != "advisory_only" || got.Budget.Outcome != "inconclusive" || got.Confidence != "unknown" || got.Budget.RoundsUsed != 1 || got.Budget.ToolCallsUsed != 0 || got.Budget.TotalTokens != 700 || got.Budget.ValidationFailures != 0 || len(got.ToolsUsed) != 0 || !strings.Contains(got.Answer, "no live cluster verification") || !strings.Contains(got.Answer, "rseq") || !strings.Contains(got.RecommendedAction, "ownership") {
		t.Fatalf("advice was lost or overstated: %+v err=%v", got, err)
	}
}

func TestAgentLoopStillRejectsZeroToolLiveFinding(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}}
	state := testAgentState(defaultTestBudget())
	state.Classification = QueryClassification{Intent: QueryIntentUnknown}
	modelStep := func(context.Context, int, time.Duration, AgentRequest) (AgentResponse, error) {
		return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"The cluster is healthy.","confidence":"high","uncertainty":[],"recommended_action":"No changes.","evidence_used":["http.ask"]}`}, Usage: TokenUsage{TotalTokens: 10}}, nil
	}
	got, err := service.runAgentLoopWithSteps(context.Background(), Request{Source: SourceHTTPAsk, Question: "Is the cluster healthy now?"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk}, state, modelStep, nil)
	if err != nil || got.Budget.Outcome == "answered" || got.Budget.ExecutionMode == "advisory" || got.Budget.ValidationFailures != 1 || got.Budget.RoundsUsed != 2 || got.Budget.StopReason != "evidence_collection_not_started" || !strings.Contains(got.Budget.LastValidationError, "successful investigation tool") || strings.Contains(got.Answer, "The cluster is healthy.") {
		t.Fatalf("live-state evidence requirement weakened: %+v err=%v", got, err)
	}
}

func TestAdvisoryRejectsProviderTruncationEvenWithValidJSON(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}}
	state := testAgentState(defaultTestBudget())
	state.Budget.MaxRounds = 1
	state.Classification = QueryClassification{Intent: QueryIntentAdvisory, Recognized: true}
	req := Request{Source: SourceHTTPAsk, Question: "What does the reported ownership mismatch mean?"}
	modelStep := func(context.Context, int, time.Duration, AgentRequest) (AgentResponse, error) {
		return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"Check the reported ownership mismatch;","confidence":"unknown","uncertainty":["Current state not verified."],"recommended_action":"Verify ownership.","evidence_used":["http.ask"]}`}, FinishReason: "length", Usage: TokenUsage{TotalTokens: 100}}, nil
	}
	got, err := service.runAgentLoopWithSteps(context.Background(), req, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk, Summary: req.Question}, state, modelStep, nil)
	if err != nil || got.Budget.StopReason != "model_output_limit" || got.Budget.OutputTruncations != 1 || strings.Contains(got.Answer, "Check the reported ownership mismatch") {
		t.Fatalf("actual provider truncation was accepted: %+v err=%v", got, err)
	}
}

func TestAgentFallbackRecoversMissingEvidenceWithCollectionOnlyRetry(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}}
	state := testAgentState(defaultTestBudget())
	state.Classification = QueryClassification{Intent: QueryIntentPodIssues, Recognized: true, Arguments: QueryArguments{PodState: "restarting"}}
	req := Request{Source: SourceHTTPAsk, Question: "Are there any workloads experiencing repeated container restarts, and what might be causing them?"}
	modelStep := func(_ context.Context, round int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		switch round {
		case 1:
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"Repeated restarts may indicate probe failures.","confidence":"unknown","uncertainty":["No observations."],"recommended_action":"Inspect Pod status.","evidence_used":["http.ask"]}`}, FinishReason: "stop", Usage: TokenUsage{TotalTokens: 100}}, nil
		case 2:
			if request.ToolChoice != "required" || request.ResponseFormat != nil || len(request.Tools) != len(state.Definitions) || !strings.Contains(request.Messages[len(request.Messages)-1].Content, "Collect relevant evidence now") {
				t.Fatalf("missing collection-only recovery: %+v", request)
			}
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "restart-discovery", Type: "function", Function: ToolCallFunction{Name: "list_workloads", Arguments: `{"kind":"pod","pod_status":"restarting","min_restarts":2,"restart_window_seconds":600,"include_items":true}`}}}}, FinishReason: "tool_calls", Usage: TokenUsage{TotalTokens: 100}}, nil
		case 3:
			if request.ToolChoice != "none" || request.ResponseFormat == nil || len(request.Tools) != 0 {
				t.Fatalf("collection recovery must lock next round to final synthesis: %+v", request)
			}
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"One observed Pod has repeated restarts and a reported CrashLoopBackOff. The last termination was OOMKilled; memory pressure is a possible cause, but further investigation is needed.","confidence":"medium","uncertainty":["Root cause not independently verified."],"recommended_action":"Review memory limits and previous logs.","evidence_used":["list_workloads"]}`}, FinishReason: "stop", Usage: TokenUsage{TotalTokens: 100}}, nil
		default:
			t.Fatalf("unexpected extra round %d request=%+v", round, request)
			return AgentResponse{}, nil
		}
	}
	toolStep := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		if call.Function.Name != "list_workloads" || !strings.Contains(call.Function.Arguments, `"pod_status":"restarting"`) {
			t.Fatalf("unexpected tool: %+v", call)
		}
		return completedTool(ToolResult{CallID: call.ID, Name: call.Function.Name, Content: `{"ok":true,"result":[{"namespace":"apps","name":"api-0","kind":"Pod","restart_count":5,"reason":"CrashLoopBackOff","last_termination_reason":"OOMKilled"}]}`}), nil
	}
	got, err := service.runAgentLoopWithSteps(context.Background(), req, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk, Summary: req.Question}, state, modelStep, toolStep)
	if err != nil || got.Budget.Outcome != "answered" || got.Budget.RoundsUsed != 3 || got.Budget.ToolCallsUsed != 1 || got.Budget.ValidationFailures != 1 || !strings.Contains(got.Answer, "OOMKilled") {
		t.Fatalf("recovery failed: %+v err=%v", got, err)
	}
}

func TestAgentLoopUsesStructuredPartialEvidenceWithoutModelCitations(t *testing.T) {
	for _, tc := range []struct {
		name, question, content, answer string
	}{
		{"list_missing_resource_config", "Which workloads are missing CPU or memory requests and limits?", `{"ok":true,"result":{"count_complete":true,"scanned_pods":145,"checked_containers":167,"matched_count":137,"returned_count":1,"truncated":true,"items":[{"namespace":"apps","pod":"api","container":"main","missing_cpu_request":true}]}}`, "137 regular containers match in the complete scan; observed Pod 'apps/api' is missing a CPU request. Only one detail row is supplied."},
		{"get_resource_utilization", "Are there any workloads approaching their configured memory limits?", `{"ok":true,"result":{"complete":true,"selected_pod_count":145,"correlated_pod_count":140,"matched_workload_count":103,"returned_count":1,"truncated":true,"workloads":[{"namespace":"apps","name":"api","memory_bytes":{"usage":90,"limit":100,"limit_utilization_pct":90}}]}}`, "Observed workload 'apps/api' uses 90% of its configured memory limit. Other workloads may be closer; the list is incomplete."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := &Service{tools: markerToolExecutor{}}
			state := testAgentState(defaultTestBudget())
			state.Definitions[0].Function.Name = tc.name
			model := func(_ context.Context, round int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
				if round == 1 {
					return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "one", Type: "function", Function: ToolCallFunction{Name: tc.name, Arguments: "{}"}}}}, Usage: TokenUsage{TotalTokens: 10}}, nil
				}
				if round == 2 {
					if request.ResponseFormat != nil || len(request.Tools) == 0 {
						t.Fatalf("expected collection phase without synthesis schema: %+v", request)
					}
					return AgentResponse{Message: AgentMessage{Role: "assistant", Content: "Collection complete."}, Usage: TokenUsage{TotalTokens: 10}}, nil
				}
				if round != 3 {
					t.Fatalf("unexpected synthesis retry: %d", round)
				}
				if request.ResponseFormat == nil {
					t.Fatal("synthesis response format is nil")
				}
				schema := request.ResponseFormat.(map[string]any)["json_schema"].(map[string]any)["schema"].(map[string]any)
				if schema["properties"].(map[string]any)["evidence_used"] != nil {
					t.Fatal("model is still responsible for evidence provenance")
				}
				// Legacy metadata is deliberately incorrect. Go owns the actual
				// observed-tool record; the answer still has to pass grounding.
				return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"` + tc.answer + `","confidence":"high","uncertainty":[],"recommended_action":"Inspect observed configuration.","evidence_used":["Trigger evidence: '` + tc.question + `'"]}`}, Usage: TokenUsage{TotalTokens: 10}}, nil
			}
			tool := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
				return completedTool(ToolResult{CallID: call.ID, Name: tc.name, Content: tc.content}), nil
			}
			got, err := service.runAgentLoopWithSteps(context.Background(), Request{Source: SourceHTTPAsk, Question: tc.question}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk, Summary: tc.question}, state, model, tool)
			if err != nil || got.Budget.Outcome != "answered" || got.Budget.RoundsUsed != 3 || got.Budget.ToolCallsUsed != 1 || got.Budget.ValidationFailures != 0 || got.Confidence != "medium" || len(got.ToolsUsed) != 1 || got.ToolsUsed[0] != tc.name || len(got.Evidence) != 1 || got.Evidence[0].Outcome != EvidencePartial || !strings.Contains(strings.Join(got.Uncertainty, " "), "partial") {
				t.Fatalf("partial evidence was discarded or overstated: %+v err=%v", got, err)
			}
		})
	}
}

func TestAgentLoopCompactsOneGroundingRepair(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}}
	state := testAgentState(defaultTestBudget())
	model := func(_ context.Context, round int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		if round == 1 {
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "one", Type: "function", Function: ToolCallFunction{Name: "list_workloads", Arguments: "{}"}}}}, Usage: TokenUsage{TotalTokens: 10}}, nil
		}
		if round == 2 {
			if len(request.Tools) == 0 || request.ResponseFormat != nil {
				t.Fatalf("expected collection phase without synthesis schema: %+v", request)
			}
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: "Collection complete."}, Usage: TokenUsage{TotalTokens: 10}}, nil
		}
		if round == 4 {
			if len(request.Tools) != 0 || request.ToolChoice != "none" || !strings.Contains(request.Messages[len(request.Messages)-1].Content, "unobserved resource") {
				t.Fatalf("repair was not compact synthesis: %+v", request)
			}
			for _, message := range request.Messages {
				if message.Role == "assistant" || message.Role == "tool" {
					t.Fatalf("rejected transcript retained: %+v", request)
				}
			}
		}
		if round > 4 {
			t.Fatal("unbounded final-answer repair")
		}
		return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"Pod 'apps/fake' failed in round ` + string(rune('0'+round)) + `.","confidence":"high","uncertainty":[],"recommended_action":"Inspect it."}`}, Usage: TokenUsage{TotalTokens: 10}}, nil
	}
	tool := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		return completedTool(ToolResult{CallID: call.ID, Name: call.Function.Name, Content: `{"ok":true,"result":{"items":[{"namespace":"apps","name":"real"}],"truncated":true}}`}), nil
	}
	got, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "inspect"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk}, state, model, tool)
	if err != nil || got.Budget.Outcome == "answered" || got.Budget.StopReason != "no_progress" || got.Budget.SynthesisCompactions != 2 || got.Budget.ValidationFailures != 2 || got.Budget.RoundsUsed != 4 || strings.Contains(got.Answer, "apps/fake") {
		t.Fatalf("invalid repair was accepted or retried: %+v err=%v", got, err)
	}
}
