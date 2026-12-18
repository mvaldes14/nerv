package investigation

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"
)

const paperlessLogs = "ext_signoz_signoz_search_logs"

func TestPaperlessProgressiveDiscoveryReplay(t *testing.T) {
	// Reconstructed incident, not a recorded model transcript. Schema inputs
	// are the native catalog at the baseline revision and existing MCP fixtures.
	var native []ToolDefinition
	readReplayJSON(t, "testdata/paperless-native-tools.json", &native)
	var remote []struct {
		Name        string
		InputSchema map[string]any
	}
	readReplayJSON(t, "../mcp/testdata/signoz-tool-inputs.json", &remote)
	var mcp []ToolDefinition
	for _, tool := range remote {
		mcp = append(mcp, ToolDefinition{Type: "function", Function: ToolFunction{Name: tool.Name, Description: strings.ReplaceAll(tool.Name, "_", " "), Parameters: tool.InputSchema}})
	}
	registry := testRegistry(t, testCatalog{defs: native}, 4096, ToolProvider{Namespace: "signoz", Revision: "fixture", Executor: testCatalog{defs: mcp}})
	definitions, bindings := toolCatalogSnapshot(registry)
	if requestByteSize(native) != 15544 {
		t.Fatal("unexpected native baseline")
	}

	for _, progressive := range []bool{false, true} {
		label := "before"
		if progressive {
			label = "after"
		}
		t.Run(label, func(t *testing.T) {
			state := agentLoopStart{StartedAt: time.Now(), Budget: defaultTestBudget(), Definitions: definitions, Bindings: bindings, Progressive: progressive}
			var executed []string
			service := &Service{}
			question := Request{Question: "Why did Paperless fail to process documents in the last hour?"}
			got, err := service.runAgentLoopWithSteps(t.Context(), question, Decision{Action: "investigate"}, Evidence{}, state, func(_ context.Context, round int, _ time.Duration, req AgentRequest) (AgentResponse, error) {
				call := func(id, name, args string) ToolCall {
					if !hasToolDefinition(req.Tools, name) {
						t.Fatalf("round %d: %s is not active", round, name)
					}
					return providerTestCall(id, name, args)
				}
				msg := AgentMessage{Role: "assistant"}
				switch {
				case progressive && round == 1:
					if len(req.Tools) != 1 || !strings.Contains(req.Messages[0].Content, paperlessLogs) || !strings.Contains(req.Messages[0].Content, "list_workloads") {
						t.Fatal("expected compact catalog and activation only")
					}
					msg.ToolCalls = []ToolCall{call("discover", discoveryToolName, `{"names":["`+paperlessLogs+`","list_workloads"]}`)}
				case (!progressive && round == 1) || (progressive && round == 2):
					msg.ToolCalls = []ToolCall{call("initial", paperlessLogs, `{"service":"paperless","timeRange":"1h"}`)}
				case len(req.Tools) == 0:
					msg.Content = `{"answer":"Log search failed; the cause could not be determined.","confidence":"unknown","uncertainty":["No correlated evidence."],"recommended_action":"Identify the workload and retry with scoped filters."}`
					if progressive {
						if round != 4 || !strings.Contains(req.Messages[0].Content, "Tools are disabled") || !strings.Contains(req.Messages[len(req.Messages)-1].Content, "evidence_sufficient") {
							t.Fatalf("unexpected synthesis at round %d", round)
						}
						msg.Content = `{"answer":"Found 'documents/paperless-web'. Refined logs show a processing timeout, but the cause is not established.","confidence":"low","uncertainty":["No evidence identifies the source of the timeout."],"recommended_action":"Correlate timeout timestamps with worker and dependency telemetry.","evidence_sufficient":false}`
					}
				default:
					if !progressive || !strings.Contains(req.Messages[len(req.Messages)-1].Content, "ambiguous service selector") {
						t.Fatalf("expected failed query before refinement: round %d", round)
					}
					msg.ToolCalls = []ToolCall{
						call("refined", paperlessLogs, `{"searchScope":"body","searchText":"paperless","timeRange":"1h","limit":5}`),
						call("identity", "list_workloads", `{"name_contains":"paperless"}`),
					}
				}
				// Simulated provider usage: same byte-to-token approximation on
				// both runs, independent of NERV's production preflight estimator.
				req.MaxOutputTokens = 0
				input, output := (requestByteSize(req)+3)/4, (requestByteSize(msg)+3)/4
				return AgentResponse{Message: msg, Usage: TokenUsage{Available: true, InputTokens: input, OutputTokens: output, TotalTokens: input + output}}, nil
			}, func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
				executed = append(executed, call.ID)
				var content string
				switch call.ID {
				case "initial":
					content = `{"ok":false,"error":"ambiguous service selector"}`
				case "refined":
					content = `{"ok":true,"result":{"logs":[{"body":"paperless processing timeout","timestamp":"2026-01-01T00:10:00Z"}]}}`
				case "identity":
					content = `{"ok":true,"result":{"items":[{"namespace":"documents","name":"paperless-web","kind":"Deployment"}],"matched_count":1,"count_complete":true}}`
				default:
					t.Fatalf("unexpected dispatch: %+v", call)
				}
				return completedTool(ToolResult{Content: content}), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			var schemaBytes, capabilityBytes int
			baseSystemBytes := requestByteSize(AgentMessage{Role: "system", Content: agentSystemPrompt()})
			for _, req := range got.Budget.ModelRequests {
				schemaBytes += req.ToolDefinitionBytes
				if req.Mode == "tool_enabled" {
					capabilityBytes += req.ToolDefinitionBytes + req.SystemMessageBytes - baseSystemBytes
				}
			}
			t.Logf("simulated input=%d output=%d total=%d, rounds=%d charged calls=%d executions=%d, schema bytes first=%d aggregate=%d, capability bytes incl. catalog/prompt=%d, outcome=%s", got.Budget.InputTokens, got.Budget.OutputTokens, got.Budget.TotalTokens, got.Budget.RoundsUsed, got.Budget.ToolCallsUsed, len(executed), got.Budget.ModelRequests[0].ToolDefinitionBytes, schemaBytes, capabilityBytes, got.Budget.Outcome)
			if progressive {
				if !slices.Equal(executed, []string{"initial", "refined", "identity"}) || len(got.Evidence) != 3 || got.Budget.ToolCallsUsed != 4 || got.Budget.Outcome != "inconclusive" || got.Budget.StopReason != "insufficient_evidence" || !strings.Contains(got.Answer, "cause is not established") || got.Budget.TotalTokens >= state.Budget.MaxTokens || schemaBytes >= requestByteSize(definitions)/2 || capabilityBytes >= requestByteSize(definitions) {
					t.Fatalf("progressive replay did not find identity and preserve uncertainty within budget: %+v", got)
				}
			} else if !slices.Equal(executed, []string{"initial"}) || len(got.Budget.SynthesisTransitions) != 1 || got.Budget.SynthesisTransitions[0].Reason != "token_reserve" {
				t.Fatalf("baseline did not reproduce early synthesis: %+v", got)
			}
		})
	}
}

func readReplayJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, value); err != nil {
		t.Fatal(err)
	}
}

func TestActivationUsesSnapshotOrderAndRejectsUnapprovedAliases(t *testing.T) {
	defs := []ToolDefinition{providerTestDefinition("native"), providerTestDefinition("ext_obs_remote")}
	for _, args := range []string{`{"names":["ext_obs_remote","unapproved"]}`, `{"names":["native","native"]}`, `{"names":["native"],"other":true}`, `{"names":[]}`} {
		if selected, result := activateTools(providerTestCall("1", discoveryToolName, args), defs); selected != nil || result.Error == "" {
			t.Fatalf("accepted invalid activation: %s", args)
		}
	}
	selected, result := activateTools(providerTestCall("2", discoveryToolName, `{"names":["ext_obs_remote","native"]}`), defs)
	if result.Error != "" || len(selected) != 2 || selected[0].Function.Name != "native" || strings.Contains(result.Content, "parameters") {
		t.Fatalf("unexpected activation: %+v %+v", selected, result)
	}
}

func TestDiscoveryDoesNotDispatchUnactivatedTools(t *testing.T) {
	state := testAgentState(defaultTestBudget())
	state.Progressive = true
	state.Budget.MaxRounds = 5
	state.Definitions = append(state.Definitions, providerTestDefinition("ext_obs_search"))
	var executed []string
	got, err := (&Service{}).runAgentLoopWithSteps(t.Context(), Request{}, Decision{}, Evidence{}, state, func(_ context.Context, round int, _ time.Duration, req AgentRequest) (AgentResponse, error) {
		reply := AgentResponse{Message: AgentMessage{Role: "assistant"}, Usage: TokenUsage{TotalTokens: 10}}
		switch round {
		case 1:
			reply.Message.ToolCalls = []ToolCall{
				providerTestCall("activate-native", discoveryToolName, `{"names":["list_workloads"]}`),
				providerTestCall("premature", "list_workloads", `{}`),
			}
		case 2:
			if !hasToolDefinition(req.Tools, "list_workloads") || hasToolDefinition(req.Tools, "ext_obs_search") {
				t.Fatal("first active set not reflected in schemas")
			}
			reply.Message.ToolCalls = []ToolCall{
				providerTestCall("activate-remote", discoveryToolName, `{"names":["ext_obs_search"]}`),
				providerTestCall("native", "list_workloads", `{}`),
			}
		case 3:
			if hasToolDefinition(req.Tools, "list_workloads") || !hasToolDefinition(req.Tools, "ext_obs_search") {
				t.Fatal("replacement active set not reflected in schemas")
			}
			reply.Message.ToolCalls = []ToolCall{providerTestCall("remote", "ext_obs_search", `{}`)}
		default:
			reply.Message.Content = `{"answer":"Two observations were collected.","confidence":"medium","uncertainty":[],"recommended_action":"Review observations.","evidence_sufficient":true}`
		}
		return reply, nil
	}, func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		executed = append(executed, call.ID)
		return completedTool(ToolResult{Content: `{"ok":true,"result":{"observed":true}}`}), nil
	})
	if err != nil || !slices.Equal(executed, []string{"native", "remote"}) || got.Budget.ToolCallsUsed != 5 || len(got.Evidence) != 3 || got.Evidence[0].Outcome == EvidenceSuccess || !slices.Equal(got.ToolsUsed, []string{"list_workloads", "ext_obs_search"}) {
		t.Fatalf("discovery bypassed authorization, budget, or provenance: %+v %v", got, err)
	}
}

func TestSuccessfulEmptySearchDoesNotEstablishCause(t *testing.T) {
	state := testAgentState(defaultTestBudget())
	state.Progressive = true
	state.Budget.MaxRounds = 5
	state.Definitions = []ToolDefinition{providerTestDefinition("ext_obs_search")}
	calls := 0
	got, err := (&Service{}).runAgentLoopWithSteps(t.Context(), Request{}, Decision{}, Evidence{}, state, func(_ context.Context, round int, _ time.Duration, req AgentRequest) (AgentResponse, error) {
		reply := AgentResponse{Message: AgentMessage{Role: "assistant"}, Usage: TokenUsage{TotalTokens: 10}}
		switch round {
		case 1:
			reply.Message.ToolCalls = []ToolCall{providerTestCall("activate", discoveryToolName, `{"names":["ext_obs_search"]}`)}
		case 2:
			reply.Message.ToolCalls = []ToolCall{providerTestCall("first", "ext_obs_search", `{"query":"service"}`)}
		case 4:
			if !strings.Contains(req.Messages[len(req.Messages)-1].Content, "one attempt did not resolve") {
				t.Fatal("expected chance to refine the initial unsuccessful search")
			}
			reply.Message.ToolCalls = []ToolCall{providerTestCall("refined", "ext_obs_search", `{"query":"workload"}`)}
		default:
			reply.Message.Content = `{"answer":"No logs matched the supplied scopes. The cause is not established.","confidence":"high","uncertainty":["No observations of the failure."],"recommended_action":"Check independent observations.","evidence_sufficient":false}`
		}
		return reply, nil
	}, func(_ context.Context, _ int, _ time.Duration, _ ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		calls++
		return completedTool(ToolResult{Content: `{"ok":true,"result":{"logs":[]}}`}), nil
	})
	if err != nil || calls != 2 || got.Budget.Outcome != "inconclusive" || got.Confidence != "low" || !slices.Equal(got.ToolsUsed, []string{"ext_obs_search"}) || len(got.Evidence) != 2 || got.Evidence[0].Outcome != EvidenceSuccess || got.Evidence[1].Outcome != EvidenceSuccess {
		t.Fatalf("successful execution was mistaken for sufficient evidence: %+v %v", got, err)
	}
}

func TestCollectionEstimateUsesProviderInputOnlyForMatchingToolSet(t *testing.T) {
	req := AgentRequest{Tools: []ToolDefinition{discoveryTool(), providerTestDefinition("native")}}
	previous := collectionEstimate{toolNames: collectionToolKey(req), predicted: 3000, actual: 2100}
	if got := previous.input(req, 3200); got != 2300 {
		t.Fatalf("estimate = %d", got)
	}
	req.Tools = req.Tools[1:] // Last collection round omits the local capability.
	if got := previous.input(req, 2900); got != 2100 {
		t.Fatalf("estimate without activation = %d", got)
	}
	req.Tools = []ToolDefinition{providerTestDefinition("different")}
	if got := previous.input(req, 2800); got != 2800 {
		t.Fatalf("changed tool set estimate = %d", got)
	}
}
