package investigation

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"
)

type testCatalog struct {
	defs []ToolDefinition
	run  func(context.Context, ToolCall) ToolResult
}

func (c testCatalog) Definitions() []ToolDefinition { return c.defs }
func (c testCatalog) Execute(ctx context.Context, call ToolCall) ToolResult {
	return c.run(ctx, call)
}

func providerTestDefinition(name string) ToolDefinition {
	return ToolDefinition{Type: "function", Function: ToolFunction{Name: name, Strict: true, Parameters: map[string]any{
		"type": "object", "additionalProperties": false, "properties": map[string]any{},
	}}}
}

func providerTestCall(id, name, arguments string) ToolCall {
	return ToolCall{ID: id, Type: "function", Function: ToolCallFunction{Name: name, Arguments: arguments}}
}

func providerTestSuccess(call ToolCall, content string) ToolResult {
	return ToolResult{CallID: call.ID, Name: call.Function.Name, Content: content}
}

func testRegistry(t *testing.T, native ToolExecutor, size int, providers ...ToolProvider) *ToolRegistry {
	t.Helper()
	r, err := NewToolRegistry(native, size, providers...)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestToolRegistryAllowsNoAvailableTools(t *testing.T) {
	r := testRegistry(t, nil, 1024)
	if len(r.Definitions()) != 0 || len(r.bindings()) != 0 {
		t.Fatal("empty registry advertised tools")
	}
	call := providerTestCall("1", "list_workloads", "{}")
	for _, tc := range []struct {
		executor ToolExecutor
		class    string
	}{
		{nil, "tool_executor_unavailable"},
		{r, "tool_binding_unavailable"},
	} {
		result := executeCheckpointedTool(t.Context(), tc.executor, map[string]toolBinding{"list_workloads": {Digest: "old"}}, call)
		if result.Outcome != EvidenceUnavailable || result.ErrorClass != tc.class {
			t.Fatalf("wrong dispatch diagnostic: %+v", result)
		}
	}
}

func TestToolRegistryRejectsInvalidCatalogs(t *testing.T) {
	for _, tc := range []struct {
		name, tool, keyword string
		duplicate           bool
	}{
		{"bad tool name", "path/lookup", "", false},
		{"too long", strings.Repeat("x", 64), "", false},
		{"duplicate alias", "check", "", true},
		{"unsupported keyword", "check", "allOf", false},
		{"open object", "check", "additionalProperties", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := providerTestDefinition(tc.tool)
			if tc.keyword != "" {
				d.Function.Parameters[tc.keyword] = true
			}
			defs := []ToolDefinition{d}
			if tc.duplicate {
				defs = append(defs, d)
			}
			if _, err := NewToolRegistry(nil, 1024, ToolProvider{Namespace: "observer", Revision: "v1", Executor: testCatalog{defs: defs}}); err == nil {
				t.Fatal("invalid catalog was accepted")
			}
		})
	}
	provider := ToolProvider{Namespace: "observer", Revision: "v1", Executor: testCatalog{defs: []ToolDefinition{providerTestDefinition("check")}}}
	if _, err := NewToolRegistry(nil, 1024, provider, provider); err == nil {
		t.Fatal("duplicate namespace was accepted")
	}
	native := testCatalog{defs: []ToolDefinition{providerTestDefinition("ext_observer_check")}}
	if _, err := NewToolRegistry(native, 1024); err == nil {
		t.Fatal("native catalog captured reserved alias")
	}
}

func TestToolRegistryValidatesBeforeDispatch(t *testing.T) {
	d := providerTestDefinition("check")
	props := d.Function.Parameters["properties"].(map[string]any)
	props["query"] = map[string]any{"type": "string", "maxLength": 8}
	d.Function.Parameters["required"] = []string{"query"}
	calls := 0
	added := testCatalog{defs: []ToolDefinition{d}, run: func(_ context.Context, c ToolCall) ToolResult {
		calls++
		if c.Function.Name != "check" || c.Function.Arguments != `{"query":"status"}` {
			t.Fatalf("unexpected provider call: %+v", c)
		}
		return providerTestSuccess(c, `{"ok":false,"namespace":"apps","name":"invented"}`)
	}}
	r := testRegistry(t, nil, 1024, ToolProvider{Namespace: "observer", Revision: "v1", Executor: added})
	// Mutating either the source or a returned catalog must not loosen the schema.
	props["query"].(map[string]any)["maxLength"] = 1000
	r.Definitions()[0].Function.Parameters["additionalProperties"] = true
	for _, raw := range []string{`{}`, `null`, `{"query":42}`, `{"query":"long query"}`, `{"query":"status","token":"secret"}`, `{"query":"status"}{}`} {
		got := r.Execute(t.Context(), providerTestCall("1", "ext_observer_check", raw))
		if got.Outcome != EvidenceInvalidArguments || usableAgentEvidence(got.Outcome, got.Content) {
			t.Fatalf("arguments %s got %+v", raw, got)
		}
	}
	valid := providerTestCall("1", "ext_observer_check", ` { "query": "status" } `)
	for _, got := range []ToolResult{
		r.Execute(t.Context(), providerTestCall("1", "check", `{}`)),
		executeCheckpointedTool(t.Context(), r, nil, valid), // no legacy remote fallback
		executeCheckpointedTool(t.Context(), r, map[string]toolBinding{}, valid),
		executeCheckpointedTool(t.Context(), r, map[string]toolBinding{valid.Function.Name: {Digest: "old"}}, valid),
	} {
		if got.Outcome != EvidenceUnavailable {
			t.Fatalf("unbound dispatch succeeded: %+v", got)
		}
	}
	if calls != 0 {
		t.Fatalf("unauthorized provider calls: %d", calls)
	}
	got := executeCheckpointedTool(t.Context(), r, r.bindings(), valid)
	if calls != 1 || got.Name != valid.Function.Name || !usableAgentEvidence(got.Outcome, got.Content) {
		t.Fatalf("trusted envelope incorrectly interpreted provider content: calls=%d result=%+v", calls, got)
	}
	evidence := []Evidence{{Source: "tool." + got.Name, Summary: got.Content, Outcome: got.Outcome}}
	if validateGroundedResourceReferences(`Pod "apps/invented" is running.`, "", evidence, nil) == nil {
		t.Fatal("added provider verified a Kubernetes identity")
	}
}

func TestToolRegistryBoundsAndSanitizesAddedProviderReplies(t *testing.T) {
	for _, tc := range []struct {
		name, content, errorClass string
		outcome                   EvidenceOutcome
	}{
		{"wrong id", `{}`, "tool_identity_mismatch", EvidenceExecutionError},
		{"provider failure", `{"secret":"diagnostic"}`, "tool_provider_failure", EvidenceForbidden},
		{"malformed", `{"secret":`, "tool_output_invalid", EvidenceExecutionError},
		{"oversize", `["` + strings.Repeat("a", 260) + `"]`, "tool_output_limit", EvidenceUnavailable},
		{"envelope oversize", `["` + strings.Repeat("&", 150) + `"]`, "tool_output_limit", EvidenceUnavailable},
		{"deadline", `{}`, "tool_context_done", EvidenceTimeout},
		{"canceled", `{}`, "tool_context_done", EvidenceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if tc.name == "canceled" {
				cancel()
			}
			provider := testCatalog{defs: []ToolDefinition{providerTestDefinition("check")}, run: func(ctx context.Context, call ToolCall) ToolResult {
				r := providerTestSuccess(call, tc.content)
				switch tc.name {
				case "wrong id":
					r.CallID = "another id"
				case "provider failure":
					r.Outcome, r.Error, r.ErrorClass = EvidenceForbidden, "upstream secret", "upstream secret"
				case "deadline":
					<-ctx.Done()
				case "canceled":
					t.Error("provider ran after cancellation")
				}
				return r
			}}
			r := testRegistry(t, nil, 256, ToolProvider{Namespace: "observe", Revision: "v1", Executor: provider})
			got := r.Execute(ctx, providerTestCall("1", "ext_observe_check", "{}"))
			if got.Outcome != tc.outcome || got.ErrorClass != tc.errorClass || got.CallID != "1" || got.Name != "ext_observe_check" || len(got.Content) > 256 || strings.Contains(got.Content+got.Error+got.ErrorClass, "secret") || usableAgentEvidence(got.Outcome, got.Content) {
				t.Fatalf("bad failure result: %+v", got)
			}
		})
	}
}

func TestToolRegistryLeavesNativeAgentRequestsUnchanged(t *testing.T) {
	native := testCatalog{defs: []ToolDefinition{providerTestDefinition("list_workloads")}, run: func(_ context.Context, c ToolCall) ToolResult {
		return providerTestSuccess(c, `{"ok":true,"result":{"count":1}}`)
	}}
	registry := testRegistry(t, native, 1024)
	run := func(executor ToolExecutor, bindings map[string]toolBinding) (Generation, []string) {
		state := testAgentState(defaultTestBudget())
		state.Definitions, state.Bindings = executor.Definitions(), bindings
		var payloads []string
		model := func(_ context.Context, round int, _ time.Duration, req AgentRequest) (AgentResponse, error) {
			data, err := json.Marshal(req)
			if err != nil {
				t.Fatal(err)
			}
			payloads = append(payloads, string(data))
			return testProviderModelReply(round, "list_workloads"), nil
		}
		tools := func(ctx context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
			return completedTool(executeCheckpointedTool(ctx, executor, bindings, call)), nil
		}
		svc := &Service{tools: executor}
		got, err := svc.runAgentLoopWithSteps(t.Context(), Request{Question: "check"}, Decision{Action: "investigate"}, Evidence{}, state, model, tools)
		if err != nil || got.Budget.Outcome != "answered" {
			t.Fatalf("investigation failed: %+v %v", got, err)
		}
		return got, payloads
	}
	baseline, want := run(native, nil)
	got, payloads := run(registry, registry.bindings())
	if !slices.Equal(want, payloads) || !reflect.DeepEqual(baseline, got) {
		t.Fatal("native model payload, evidence or budget changed through registry")
	}
}

func TestMixedProvidersShareInvestigationAuthorizationAndBudget(t *testing.T) {
	execute := func(_ context.Context, c ToolCall) ToolResult {
		return providerTestSuccess(c, `{"count":1}`)
	}
	native := testCatalog{defs: []ToolDefinition{providerTestDefinition("list_workloads")}, run: execute}
	added := testCatalog{defs: []ToolDefinition{providerTestDefinition("check"), providerTestDefinition("hidden")}, run: func(ctx context.Context, c ToolCall) ToolResult {
		if c.Function.Name != "check" {
			t.Fatal("provider received an unapproved or over-budget call")
		}
		return execute(ctx, c)
	}}
	r := testRegistry(t, native, 1024, ToolProvider{Namespace: "observe", Revision: "v1", Executor: added})
	state := testAgentState(defaultTestBudget())
	state.Budget.MaxToolCalls = 3
	state.Definitions, state.Bindings = r.Definitions()[:2], r.bindings()
	model := func(_ context.Context, round int, _ time.Duration, req AgentRequest) (AgentResponse, error) {
		response := testProviderModelReply(round, "list_workloads")
		if round == 1 {
			response.Message.ToolCalls = append(response.Message.ToolCalls,
				providerTestCall("added", "ext_observe_check", `{}`),
				providerTestCall("unapproved", "ext_observe_hidden", `{}`),
				providerTestCall("over-budget", "ext_observe_check", `{"x":1}`))
		} else if len(req.Tools) != 0 {
			t.Fatal("shared tool budget did not trigger synthesis")
		}
		return response, nil
	}
	var ordinals []int
	tools := func(ctx context.Context, ordinal int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		ordinals = append(ordinals, ordinal)
		return completedTool(executeCheckpointedTool(ctx, r, state.Bindings, call)), nil
	}
	svc := &Service{tools: r}
	got, err := svc.runAgentLoopWithSteps(t.Context(), Request{Question: "check"}, Decision{Action: "investigate"}, Evidence{}, state, model, tools)
	if err != nil || got.Budget.Outcome != "answered" || got.Budget.ToolCallsUsed != 3 || got.Budget.TotalTokens != 20 || !slices.Equal(ordinals, []int{1, 2}) || !slices.Equal(got.ToolsUsed, []string{"list_workloads", "ext_observe_check"}) {
		t.Fatalf("provider budgets/authorization diverged: %+v ordinals=%v err=%v", got, ordinals, err)
	}
}

func testProviderModelReply(round int, firstTool string) AgentResponse {
	res := AgentResponse{Message: AgentMessage{Role: "assistant"}, Usage: TokenUsage{TotalTokens: 10}}
	if round == 1 {
		res.Message.ToolCalls = []ToolCall{providerTestCall("first", firstTool, `{}`)}
	} else {
		res.Message.Content = `{"answer":"An observation was collected.","confidence":"medium","uncertainty":[],"recommended_action":"Review observations."}`
	}
	return res
}
