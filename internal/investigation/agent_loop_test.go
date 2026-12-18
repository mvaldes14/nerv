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
		MaxRounds:               4,
		MaxToolCalls:            6,
		Timeout:                 time.Minute,
		MaxTokens:               12000,
		FinalAnswerTokenReserve: 2048,
		ToolConcurrency:         2,
		ModelTimeout:            time.Second,
		ToolTimeout:             time.Second,
		MaxEvidenceBytes:        4096,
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
			t.Fatalf("final round must reserve turn for synthesis: %+v", request)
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
	if got.Budget.ModelRequests[3].Mode != "synthesis" || got.Budget.ModelRequests[3].ToolDefinitionBytes != 0 || got.Budget.ModelRequests[3].ResponseSchemaBytes == 0 || got.Budget.ModelRequests[3].SystemMessageBytes == 0 || got.Budget.ModelRequests[3].UserMessageBytes == 0 || got.Budget.ModelRequests[3].AssistantMessageBytes == 0 {
		t.Fatalf("synthesis request included tool definitions: %#v", got.Budget.ModelRequests[3])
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
	toolStep := func(ctx context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		return completedTool(executeCheckpointedTool(ctx, service.tools, nil, call)), nil
	}
	generation, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "check workloads"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk, Summary: "check workloads"}, testAgentState(defaultTestBudget()), modelStep, toolStep)
	if err != nil {
		t.Fatal(err)
	}
	if len(generation.AttemptedTools) != 1 || generation.AttemptedTools[0] != "list_workloads" || len(generation.ToolsUsed) != 0 {
		t.Fatalf("attempted=%v successful=%v", generation.AttemptedTools, generation.ToolsUsed)
	}
	if len(generation.Evidence) != 1 || generation.Evidence[0].Outcome != EvidenceUnavailable || generation.Evidence[0].ErrorClass != "tool_executor_unavailable" {
		t.Fatalf("executor unavailability not retained: %#v", generation.Evidence)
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
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: "Collection complete; synthesize the observed result."}, Usage: TokenUsage{InputTokens: 7, OutputTokens: 3}}, nil
		}
		if len(request.Tools) != 1 || request.ResponseFormat != nil || request.ToolChoice != "auto" {
			t.Fatalf("expected model-selected continuation within budget: %#v", request)
		}
		last := request.Messages[len(request.Messages)-1]
		if last.Role != "user" || !strings.Contains(last.Content, "failed final-answer validation") {
			t.Fatalf("validation feedback missing: %#v", last)
		}
		cached := 12
		return AgentResponse{
			Message:  AgentMessage{Role: "assistant", Content: `{"answer":"Vault is running.","confidence":"high","uncertainty":[],"recommended_action":"Continue monitoring.","evidence_used":["list_workloads"]}`},
			Provider: "test", Model: "model", Attempts: 1, Usage: TokenUsage{InputTokens: 140, OutputTokens: 40, TotalTokens: 180, CachedInputTokens: &cached},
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
	requests := generation.Budget.ModelRequests
	if len(requests) != 3 {
		t.Fatalf("model request accounting count=%d, want 3", len(requests))
	}
	if requests[0].Round != 1 || requests[0].Mode != "tool_enabled" || requests[0].InputEstimate <= 0 || requests[0].MessageBytes <= 0 || requests[0].ToolDefinitionBytes <= 0 {
		t.Fatalf("missing collection request accounting: %#v", requests[0])
	}
	if requests[2].Mode != "tool_enabled" || requests[2].RetryReason != "final_answer_validation" || requests[2].NativeToolResultBytes <= 0 {
		t.Fatalf("missing retry/evidence accounting: %#v", requests[2])
	}
	if requests[1].ProviderTotalTokens != 0 || requests[1].TotalTokens != 10 || !requests[1].UsageAvailable {
		t.Fatalf("provider total fallback was not recorded consistently: %#v", requests[1])
	}
	var summedRoundTokens int
	for _, request := range requests {
		summedRoundTokens += request.TotalTokens
	}
	if summedRoundTokens != generation.Budget.TotalTokens {
		t.Fatalf("per-round token sum %d != aggregate %d", summedRoundTokens, generation.Budget.TotalTokens)
	}
	if requests[2].Provider != "test" || requests[2].Model != "model" || requests[2].Attempts != 1 || requests[2].InputTokens != 140 || requests[2].OutputTokens != 40 || requests[2].TotalTokens != 180 || requests[2].CachedInputTokens == nil || *requests[2].CachedInputTokens != 12 {
		t.Fatalf("missing provider usage accounting: %#v", requests[2])
	}
	if requests[2].ToolDefinitionBytes == 0 || strings.Contains(string(mustJSON(requests)), "Vault is running") || strings.Contains(string(mustJSON(requests)), "vault-0") {
		t.Fatalf("accounting leaked content: %s", mustJSON(requests))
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
		if len(request.Tools) == 0 || request.ResponseFormat != nil || request.ToolChoice != "auto" {
			t.Fatalf("model lost tool choice before budget ceiling: %#v", request)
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
		if round == 2 && (request.ToolChoice != "auto" || len(request.Tools) != 1) {
			t.Fatalf("loop changed tool authorization or selection policy: %#v", request)
		}
		return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"The requested operation was rejected as unapproved; evidence is unavailable because no approved observation could be collected.","confidence":"unknown","uncertainty":["No approved evidence was collected."] ,"recommended_action":"Use approved read-only investigation tools."}`}, Usage: TokenUsage{TotalTokens: 1}}, nil
	}
	toolStep := func(context.Context, int, time.Duration, ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		t.Fatal("unapproved tool reached executor")
		return nil, nil
	}
	generation, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "run exec"}, Decision{Action: "investigate"}, Evidence{Summary: "run exec"}, testAgentState(defaultTestBudget()), modelStep, toolStep)
	if err != nil {
		t.Fatal(err)
	}
	if generation.Budget.ToolCallsUsed != 1 || len(generation.ToolsUsed) != 0 || len(generation.AttemptedTools) != 0 || generation.Budget.StopReason != "no_usable_evidence" || generation.Budget.RoundsUsed != 2 || generation.Budget.ValidationFailures != 0 || generation.Budget.Outcome != "execution_failed" {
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

func TestAgentLoopAppliesConfiguredFinalAnswerReserve(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}, agentProvider: "test", agentModel: "model"}
	state := testAgentState(defaultTestBudget())
	initial := AgentRequest{Messages: []AgentMessage{{Role: "system", Content: agentSystemPrompt()}, {Role: "user", Content: agentUserPrompt(Request{Question: "inspect"}, Decision{Action: "investigate"}, Evidence{Summary: "inspect"})}}, Tools: state.Definitions, ToolChoice: "auto"}
	state.Budget.MaxTokens = estimateRequestTokens(initial) + state.Budget.FinalAnswerTokenReserve + 300
	calls := 0
	modelStep := func(_ context.Context, _ int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		calls++
		if calls == 1 {
			if len(request.Tools) == 0 || request.MaxOutputTokens <= 0 {
				t.Fatalf("expected bounded evidence call: %#v", request)
			}
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "one", Type: "function", Function: ToolCallFunction{Name: "list_workloads", Arguments: `{}`}}}}, Usage: TokenUsage{TotalTokens: 1}}, nil
		}
		if len(request.Tools) == 0 || request.ToolChoice != "auto" || request.MaxOutputTokens <= 0 {
			t.Fatalf("available tools or output budget were forcibly removed: %#v", request)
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
	if estimate < int(^uint(0)>>1)/2 {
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

func TestAgentLoopReservesFinalRoundForSynthesis(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}, agentProvider: "test", agentModel: "model"}
	budget := defaultTestBudget()
	budget.MaxRounds = 2
	calls := 0
	modelStep := func(_ context.Context, round int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		calls++
		if round == 1 {
			if len(request.Tools) != 1 || request.ToolChoice != "auto" {
				t.Fatalf("collection turn unexpectedly disabled: %#v", request)
			}
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "inspect", Type: "function", Function: ToolCallFunction{Name: "list_workloads", Arguments: `{}`}}}}, Usage: TokenUsage{TotalTokens: 10}}, nil
		}
		if len(request.Tools) != 0 || request.ToolChoice != "none" || request.ResponseFormat == nil {
			t.Fatalf("final round must reserve turn for synthesis: %#v", request)
		}
		return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"One workload is observed.","confidence":"medium","uncertainty":[],"recommended_action":"Review its status."}`}, Usage: TokenUsage{TotalTokens: 10}}, nil
	}
	toolCalls := 0
	toolStep := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		toolCalls++
		return completedTool(ToolResult{CallID: call.ID, Name: call.Function.Name, Content: `{"ok":true,"result":{"items":[{"namespace":"apps","name":"api"}]}}`}), nil
	}
	generation, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "inspect"}, Decision{Action: "investigate"}, Evidence{Summary: "inspect"}, testAgentState(budget), modelStep, toolStep)
	if err != nil || generation.Budget.Outcome != "answered" || generation.Budget.RoundsUsed != 2 || calls != 2 || toolCalls != 1 {
		t.Fatalf("final synthesis round not reserved: generation=%+v calls=%d tools=%d err=%v", generation, calls, toolCalls, err)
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
		if request.MaxOutputTokens <= 0 || request.MaxOutputTokens > 12000 {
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
	if generation.Budget.StopReason != "" || generation.Budget.Outcome != "answered" || generation.Budget.ToolCallsUsed != 1 || generation.Budget.ValidationFailures != 0 || generation.Budget.RoundsUsed != 2 {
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

func TestAgentLoopAccountsCompactedSynthesisAndUnavailableUsage(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}, agentProvider: "test", agentModel: "model"}
	state := testAgentState(defaultTestBudget())
	initial := AgentRequest{Messages: []AgentMessage{{Role: "system", Content: agentSystemPrompt()}, {Role: "user", Content: agentUserPrompt(Request{Question: "inspect"}, Decision{Action: "investigate"}, Evidence{Summary: "inspect"})}}, Tools: state.Definitions, ToolChoice: "auto"}
	state.Budget.MaxTokens = estimateRequestTokens(initial) + state.Budget.FinalAnswerTokenReserve + 50
	model := func(_ context.Context, round int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		if round == 1 {
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "call", Type: "function", Function: ToolCallFunction{Name: "list_workloads", Arguments: `{}`}}}}, Usage: TokenUsage{TotalTokens: 10}}, nil
		}
		return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"Observed workload apps/api is Running.","confidence":"high","uncertainty":[],"recommended_action":"Continue monitoring."}`}, Usage: TokenUsage{InputTokens: 0, OutputTokens: 0, TotalTokens: 0, Available: true}}, nil
	}
	tool := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		return completedTool(ToolResult{CallID: call.ID, Name: call.Function.Name, Content: `{"ok":true,"result":{"items":[{"namespace":"apps","name":"api","phase":"Running"}]}}`}), nil
	}
	got, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "inspect"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk, Summary: "inspect"}, state, model, tool)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Budget.ModelRequests) != 2 {
		t.Fatalf("requests = %#v", got.Budget.ModelRequests)
	}
	request := got.Budget.ModelRequests[1]
	if request.Mode != "synthesis" || request.CompactedSynthesisEvidenceBytes <= 0 || request.ResponseSchemaBytes <= 0 {
		t.Fatalf("compacted evidence/schema not measured: %#v", request)
	}
	if !request.UsageAvailable || request.InputTokens != 0 || request.OutputTokens != 0 || request.TotalTokens != 0 {
		t.Fatalf("confirmed zero usage lost: %#v", request)
	}
	var accounted int
	for _, round := range got.Budget.ModelRequests {
		accounted += round.TotalTokens
	}
	if accounted != got.Budget.TotalTokens || got.Budget.TotalTokens != 10 {
		t.Fatalf("per-round total %d does not reconcile with aggregate %d", accounted, got.Budget.TotalTokens)
	}
}

func TestAgentLoopAccountsFailedModelRequestWithoutInventingUsage(t *testing.T) {
	service := &Service{agentProvider: "test", agentModel: "model"}
	model := func(context.Context, int, time.Duration, AgentRequest) (AgentResponse, error) {
		return AgentResponse{Failure: &AgentModelFailure{Category: "provider_error", Attempt: 2}}, nil
	}
	got, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "inspect"}, Decision{Action: "investigate"}, Evidence{Summary: "inspect"}, testAgentState(defaultTestBudget()), model, nil)
	if err != nil || len(got.Budget.ModelRequests) != 1 {
		t.Fatalf("failed request accounting missing: %+v err=%v", got, err)
	}
	request := got.Budget.ModelRequests[0]
	if request.UsageAvailable || request.InputTokens != 0 || request.OutputTokens != 0 || request.TotalTokens != 0 || request.Attempts != 2 {
		t.Fatalf("failed request invented usage: %#v", request)
	}
}

func TestRetainedObservationsSkipMalformedOrAbsentResult(t *testing.T) {
	for _, raw := range []string{"not-json", "{}", `{"ok":true}`, `{"ok":true,"result":null}`, `{"ok":false,"result":{"matched_count":999}}`} {
		if got := renderRetainedObservations([]Evidence{{Source: "tool.list_workloads", Outcome: EvidenceSuccess, Summary: raw}}); got != "" {
			t.Fatalf("invalid result became an observation: %s", got)
		}
	}
}

func TestAgentLoopAcceptsToolFreeAdvisoryAnswer(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}, agentProvider: "test", agentModel: "model"}
	state := testAgentState(defaultTestBudget())
	req := Request{Source: SourceHTTPAsk, Question: "What does a process-user and data-directory ownership mismatch mean?"}
	modelStep := func(_ context.Context, round int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		if round != 1 || len(request.Tools) == 0 || request.ToolChoice != "auto" {
			t.Fatalf("unified loop did not expose optional capabilities: %+v", request)
		}
		return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"A user/owner mismatch can prevent writes or startup, but impact depends on effective UID/GID and volume permissions.","confidence":"unknown","uncertainty":["No live cluster state was requested or verified."],"recommended_action":"Compare effective process identity, security context, and mounted path ownership before changing permissions."}`}, Usage: TokenUsage{TotalTokens: 100}}, nil
	}
	got, err := service.runAgentLoopWithSteps(context.Background(), req, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk, Summary: req.Question}, state, modelStep, nil)
	if err != nil || got.Budget.Outcome != "inconclusive" || got.Budget.StopReason != "no_evidence" || got.Budget.RoundsUsed != 1 || got.Budget.ToolCallsUsed != 0 || len(got.ToolsUsed) != 0 || !strings.Contains(got.Answer, "UID/GID") {
		t.Fatalf("tool-free advisory answer rejected: %+v err=%v", got, err)
	}
}

func TestAgentLoopAcceptsExplicitCapabilityGapWithoutQuestionRouting(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}}
	state := testAgentState(defaultTestBudget())
	req := Request{Source: SourceHTTPAsk, Question: "How many times did every workload restart during the last seven days?"}
	modelStep := func(context.Context, int, time.Duration, AgentRequest) (AgentResponse, error) {
		return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"Available tools expose current Kubernetes state, not seven days of restart-counter history, so requested counts cannot be verified.","confidence":"unknown","uncertainty":["No historical metrics source is available in this investigation."],"recommended_action":"Use a historical metrics source that records restart counter changes over requested interval."}`}, Usage: TokenUsage{TotalTokens: 100}}, nil
	}
	got, err := service.runAgentLoopWithSteps(context.Background(), req, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk, Summary: req.Question}, state, modelStep, nil)
	if err != nil || got.Budget.Outcome != "inconclusive" || got.Budget.StopReason != "no_evidence" || got.Budget.RoundsUsed != 1 || got.Budget.ToolCallsUsed != 0 || !strings.Contains(got.Answer, "cannot be verified") {
		t.Fatalf("capability gap required special routing: %+v err=%v", got, err)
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
				if round == 2 && len(request.Tools) == 0 {
					t.Fatal("model lost available tools before choosing whether evidence is sufficient")
				}
				if round != 2 {
					t.Fatalf("unexpected extra model call: %d", round)
				}
				// Legacy metadata is deliberately incorrect. Go owns the actual
				// observed-tool record; the answer still has to pass grounding.
				return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"` + tc.answer + `","confidence":"high","uncertainty":[],"recommended_action":"Inspect observed configuration.","evidence_used":["Trigger evidence: '` + tc.question + `'"]}`}, Usage: TokenUsage{TotalTokens: 10}}, nil
			}
			tool := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
				return completedTool(ToolResult{CallID: call.ID, Name: tc.name, Content: tc.content}), nil
			}
			got, err := service.runAgentLoopWithSteps(context.Background(), Request{Source: SourceHTTPAsk, Question: tc.question}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk, Summary: tc.question}, state, model, tool)
			if err != nil || got.Budget.Outcome != "answered" || got.Budget.RoundsUsed != 2 || got.Budget.ToolCallsUsed != 1 || got.Budget.ValidationFailures != 0 || got.Confidence != "medium" || len(got.ToolsUsed) != 1 || got.ToolsUsed[0] != tc.name || len(got.Evidence) != 1 || got.Evidence[0].Outcome != EvidencePartial || !strings.Contains(strings.Join(got.Uncertainty, " "), "partial") {
				t.Fatalf("partial evidence was discarded or overstated: %+v err=%v", got, err)
			}
		})
	}
}

func TestAgentLoopKeepsToolChoiceAfterValidationFailure(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}}
	state := testAgentState(defaultTestBudget())
	state.Definitions = append(state.Definitions, ToolDefinition{Type: "function", Function: ToolFunction{Name: "get_cluster_health", Parameters: map[string]any{"type": "object", "additionalProperties": false}}})
	model := func(_ context.Context, round int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		switch round {
		case 1:
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "one", Type: "function", Function: ToolCallFunction{Name: "list_workloads", Arguments: "{}"}}}}, Usage: TokenUsage{TotalTokens: 10}}, nil
		case 2:
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"Pod 'apps/fake' failed.","confidence":"high","uncertainty":[],"recommended_action":"Inspect it."}`}, Usage: TokenUsage{TotalTokens: 10}}, nil
		case 3:
			if len(request.Tools) != 2 || request.ToolChoice != "auto" || request.ResponseFormat != nil {
				t.Fatalf("validation failure forced synthesis: %+v", request)
			}
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "health", Type: "function", Function: ToolCallFunction{Name: "get_cluster_health", Arguments: "{}"}}}}, Usage: TokenUsage{TotalTokens: 10}}, nil
		default:
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"Observed Pod apps/real; cluster reports healthy.","confidence":"medium","uncertainty":["Workload listing was truncated."],"recommended_action":"Review the observed Pod and retained cluster health."}`}, Usage: TokenUsage{TotalTokens: 10}}, nil
		}
	}
	tool := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		content := `{"ok":true,"result":{"items":[{"namespace":"apps","name":"real"}],"truncated":true}}`
		if call.Function.Name == "get_cluster_health" {
			content = `{"ok":true,"result":{"status":"healthy"}}`
		}
		return completedTool(ToolResult{CallID: call.ID, Name: call.Function.Name, Content: content}), nil
	}
	got, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "inspect"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk}, state, model, tool)
	if err != nil || got.Budget.Outcome != "answered" || got.Budget.ValidationFailures != 1 || got.Budget.ToolCallsUsed != 2 || got.Budget.RoundsUsed != 4 || strings.Contains(got.Answer, "apps/fake") {
		t.Fatalf("model could not recover through available tools: %+v err=%v", got, err)
	}
}
