package investigation

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"
	"github.com/google/uuid"
)

const (
	toolRecoveryChild    = "NERV_TEST_TOOL_RECOVERY_CHILD"
	toolRecoveryID       = "NERV_TEST_TOOL_RECOVERY_WORKFLOW_ID"
	toolRecoveryExitCode = 73
)

type toolRecoveryModel func(context.Context, AgentRequest) (AgentResponse, error)

func (m toolRecoveryModel) Complete(ctx context.Context, request AgentRequest) (AgentResponse, error) {
	return m(ctx, request)
}

func TestToolRegistryResumesInvestigationCheckpoints(t *testing.T) {
	databaseURL := os.Getenv("NERV_TEST_DBOS_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("NERV_TEST_DBOS_DATABASE_URL is not set")
	}
	if mode := os.Getenv(toolRecoveryChild); mode != "" {
		runToolRecoveryChild(t, databaseURL, mode, os.Getenv(toolRecoveryID))
		return
	}

	for _, mode := range []string{"legacy-native", "provider-drift"} {
		t.Run(mode, func(t *testing.T) {
			workflowID := "nerv-tool-recovery-" + uuid.NewString()
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			// A process exit, not a completed workflow or a synthetic DB row:
			// Activation (mixed mode), first execution and both model tool
			// requests are durable; second execution is not.
			child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestToolRegistryResumesInvestigationCheckpoints$")
			child.Env = append(os.Environ(), toolRecoveryChild+"="+mode, toolRecoveryID+"="+workflowID)
			output, err := child.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != toolRecoveryExitCode {
				t.Fatalf("failed to interrupt the pending tool: %v\n%s", err, output)
			}

			var nativeCalls, remoteCalls, modelCalls atomic.Int32
			native := toolRecoveryCatalog(func(_ context.Context, call ToolCall) ToolResult {
				nativeCalls.Add(1)
				return providerTestSuccess(call, `{"ok":true,"result":{"resumed":true}}`)
			})
			remote := toolRecoveryCatalog(func(_ context.Context, call ToolCall) ToolResult {
				remoteCalls.Add(1)
				return providerTestSuccess(call, `{"unexpected":true}`)
			})
			remoteRegistry := testRegistry(t, nil, 1024, ToolProvider{Namespace: "obs", Revision: "changed-route", Executor: remote})
			registry := testRegistry(t, native, 1024).WithProviderSource(func() []*ToolRegistry { return []*ToolRegistry{remoteRegistry} })
			ctxDBOS, _ := launchToolRecoveryWorkflow(t, databaseURL, workflowID, registry, func(_ context.Context, request AgentRequest) (AgentResponse, error) {
				modelCalls.Add(1)
				return toolRecoveryReply(mode, request), nil
			})
			defer dbos.Shutdown(ctxDBOS, 5*time.Second)
			// Launch recovers workflows owned by the same executor. Use the
			// existing handle ID, never start a fresh investigation here.
			handle, err := dbos.RetrieveWorkflow[Generation](ctxDBOS, workflowID)
			if err != nil {
				t.Fatal(err)
			}
			got, err := handle.GetResult(dbos.WithHandleTimeout(10 * time.Second))
			if err != nil {
				t.Fatal(err)
			}
			wantCalls := 2
			if mode == "provider-drift" {
				wantCalls++ // Local activation has no execute-tool checkpoint.
			}
			if len(got.Evidence) != 2 || !strings.Contains(got.Evidence[0].Summary, "checkpointed") || remoteCalls.Load() != 0 || modelCalls.Load() != 1 || got.Budget.ToolCallsUsed != wantCalls || got.Budget.Outcome != "answered" {
				t.Fatalf("unexpected replay output: %+v; native/remote/model calls=%d/%d/%d", got, nativeCalls.Load(), remoteCalls.Load(), modelCalls.Load())
			}
			pending := got.Evidence[1]
			if mode == "legacy-native" {
				if nativeCalls.Load() != 1 || pending.Source != "tool.pending" || pending.Outcome != EvidenceSuccess || !strings.Contains(pending.Summary, "resumed") {
					t.Fatalf("pending native tool did not resume once: calls=%d evidence=%+v", nativeCalls.Load(), pending)
				}
			} else if nativeCalls.Load() != 0 || pending.Source != "tool.ext_obs_pending" || pending.Outcome != EvidenceUnavailable || pending.ErrorClass != "tool_binding_unavailable" || !slices.Equal(got.ToolsUsed, []string{"ext_obs_complete"}) {
				t.Fatalf("checkpointed tool was lost or pending tool was rerouted: calls=%d generation=%+v", nativeCalls.Load(), got)
			}
			steps, err := dbos.GetWorkflowSteps(ctxDBOS, workflowID, dbos.WithStepsLoadOutput(true))
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, step := range steps {
				names = append(names, step.StepName)
				if step.StepName == "agent-budget-start" {
					var fields map[string]json.RawMessage
					encoded, ok := step.Output.(string)
					if !ok || json.Unmarshal([]byte(encoded), &fields) != nil || len(fields["definitions"]) == 0 {
						t.Fatalf("could not inspect start checkpoint: %v", step.Output)
					}
					_, bound := fields["tool_bindings"]
					_, progressive := fields["progressive_discovery"]
					if bound != (mode == "provider-drift") || progressive != bound {
						t.Fatalf("wrong checkpoint format for %s: %s", mode, encoded)
					}
				}
			}
			wantSteps := []string{"agent-budget-start", "agent-model-round-01", "execute-tool-01", "agent-model-round-02", "execute-tool-02", "agent-model-round-03"}
			if mode == "provider-drift" {
				wantSteps = []string{"agent-budget-start", "agent-model-round-01", "agent-model-round-02", "execute-tool-02", "agent-model-round-03", "execute-tool-03", "agent-model-round-04"}
			}
			if !slices.Equal(names, wantSteps) {
				t.Fatalf("wrong checkpoint sequence: %v", names)
			}
		})
	}
}

func runToolRecoveryChild(t *testing.T, databaseURL, mode, id string) {
	catalog := toolRecoveryCatalog(func(_ context.Context, call ToolCall) ToolResult {
		if call.Function.Name == "pending" {
			os.Exit(toolRecoveryExitCode)
		}
		return providerTestSuccess(call, `{"ok":true,"result":{"checkpointed":true}}`)
	})
	var tools ToolExecutor = catalog // No bindings: the production legacy checkpoint format.
	if mode == "provider-drift" {
		remoteRegistry := testRegistry(t, nil, 1024, ToolProvider{Namespace: "obs", Revision: "original-route", Executor: catalog})
		tools = testRegistry(t, nil, 1024).WithProviderSource(func() []*ToolRegistry { return []*ToolRegistry{remoteRegistry} })
	}
	ctx, workflow := launchToolRecoveryWorkflow(t, databaseURL, id, tools, func(_ context.Context, request AgentRequest) (AgentResponse, error) {
		return toolRecoveryReply(mode, request), nil
	})
	defer dbos.Shutdown(ctx, 5*time.Second)
	handle, err := dbos.RunWorkflow(ctx, workflow, struct{}{}, dbos.WithWorkflowID(id))
	if err != nil {
		t.Fatal(err)
	}
	result, err := handle.GetResult(dbos.WithHandleTimeout(10 * time.Second))
	t.Fatalf("workflow did not reach interruption point: %+v %v", result, err)
}

func launchToolRecoveryWorkflow(t *testing.T, databaseURL, id string, tools ToolExecutor, model toolRecoveryModel) (dbos.Context, dbos.Workflow[struct{}, Generation]) {
	t.Helper()
	cfg := dbos.Config{DatabaseURL: databaseURL, AppName: id, ExecutorID: id, ApplicationVersion: id}
	ctx, err := dbos.NewContext(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	service := &Service{tools: tools, agentBudget: defaultTestBudget()}
	workflow := func(ctx dbos.Context, _ struct{}) (Generation, error) {
		return service.runAgentLoop(ctx, ctx, model, Request{Question: "collect two observations"}, Decision{Action: "investigate"}, Evidence{})
	}
	dbos.RegisterWorkflow(ctx, workflow, dbos.WithWorkflowName("nerv.test.tool-recovery"))
	if err := dbos.Launch(ctx); err != nil {
		dbos.Shutdown(ctx, 5*time.Second)
		t.Fatal(err)
	}
	return ctx, workflow
}

func toolRecoveryCatalog(run func(context.Context, ToolCall) ToolResult) testCatalog {
	return testCatalog{defs: []ToolDefinition{providerTestDefinition("complete"), providerTestDefinition("pending")}, run: run}
}

func toolRecoveryReply(mode string, request AgentRequest) AgentResponse {
	prefix := ""
	if mode == "provider-drift" {
		prefix = "ext_obs_"
	}
	if mode == "provider-drift" && len(request.Tools) == 0 {
		reply := testProviderModelReply(4, "")
		reply.Message.Content = `{"answer":"An observation was collected.","confidence":"medium","uncertainty":[],"recommended_action":"Review observations.","evidence_sufficient":true}`
		return reply
	}
	toolMessages := 0
	for _, msg := range request.Messages {
		if msg.Role == "tool" && msg.Name != discoveryToolName {
			toolMessages++
		}
	}
	if mode == "provider-drift" && !hasToolDefinition(request.Tools, prefix+"complete") {
		reply := testProviderModelReply(1, discoveryToolName)
		reply.Message.ToolCalls[0].ID = "activate"
		reply.Message.ToolCalls[0].Function.Arguments = `{"names":["ext_obs_complete","ext_obs_pending"]}`
		return reply
	}
	switch toolMessages {
	case 0:
		return testProviderModelReply(1, prefix+"complete")
	case 1:
		reply := testProviderModelReply(1, prefix+"pending")
		reply.Message.ToolCalls[0].ID = "second"
		return reply
	default:
		return testProviderModelReply(3, "")
	}
}
