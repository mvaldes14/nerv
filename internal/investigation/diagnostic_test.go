package investigation

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"
)

func TestDiagnosticPlanAllowlistedExactTargets(t *testing.T) {
	for _, tc := range []struct {
		kind, flux, primary string
		count               int
	}{
		{"crash_loop", "", "describe_resource", 4},
		{"pending_pod", "", "describe_resource", 3},
		{"oom_killed", "", "describe_resource", 4},
		{"deployment_rollout", "", "describe_resource", 2},
		{"service_unavailable", "", "get_service_dependencies", 1},
		{"flux_reconciliation", "helmrelease", "describe_flux_resource", 1},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			req := Request{Source: SourceHTTPAsk, Question: "Why is apps/api failing?"}
			args := QueryArguments{DiagnosticKind: tc.kind, Namespace: "apps", TargetName: "api", FluxKind: tc.flux}
			if tc.kind == "crash_loop" || tc.kind == "oom_killed" {
				req.Question += " Container app."
				args.TargetContainer = "app"
			}
			classification := QueryClassification{Intent: QueryIntentDiagnostic, Recognized: true, Arguments: args}
			plan, ok := prepareDiagnosticPlan(req, classification, true, 8192)
			if !ok || len(plan.Calls) != tc.count || plan.Calls[0].Function.Name != tc.primary {
				t.Fatalf("bad plan: %+v ok=%v", plan, ok)
			}
			for _, call := range plan.Calls {
				if !strings.Contains(call.Function.Arguments, `"namespace":"apps"`) || !strings.Contains(call.Function.Arguments, `"name":"api"`) {
					t.Fatalf("scope changed: %+v", call)
				}
			}
			req.Question = "Why is something failing?"
			if _, ok := prepareDiagnosticPlan(req, classification, true, 8192); ok {
				t.Fatal("invented target accepted")
			}
		})
	}
}

func TestDiagnosticDetectorAndNovelIncidentRouting(t *testing.T) {
	req := Request{Source: SourceKubernetesDetector, Target: &Target{Namespace: "apps", Kind: "pod", Name: "api", Container: "app"}, Labels: map[string]string{"nerv_failure": "crash-loop"}}
	plan, ok := prepareDiagnosticPlan(req, QueryClassification{}, true, 8192)
	if !ok || plan.Kind != "crash_loop" {
		t.Fatalf("known detector did not route: %+v", plan)
	}
	req.Labels["nerv_failure"] = "novel"
	if _, ok := prepareDiagnosticPlan(req, QueryClassification{}, true, 8192); ok {
		t.Fatal("novel detector did not retain fallback")
	}
}

func TestDiagnosticPendingAndOOMReasonsRequireObservedStatus(t *testing.T) {
	for _, tc := range []struct {
		kind, content, want string
		answered            bool
	}{
		{"pending_pod", `{"ok":true,"result":{"namespace":"apps","name":"api","phase":"Pending","conditions":[{"type":"PodScheduled","status":"False","reason":"Unschedulable","message":"insufficient cpu"}]}}`, "Unschedulable", true},
		{"oom_killed", `{"ok":true,"result":{"namespace":"apps","name":"api","containers":[{"name":"app","state":"terminated","termination":{"reason":"OOMKilled","exitCode":137}}]}}`, "OOMKilled", true},
		{"oom_killed", `{"ok":true,"result":{"namespace":"apps","name":"api","containers":[{"name":"app","state":"terminated","termination":{"reason":"Error","exitCode":137}}]}}`, "root cause has not been established", false},
		{"crash_loop", `{"ok":true,"result":{"namespace":"apps","name":"api","containers":[{"name":"app","state":"waiting","reason":"CrashLoopBackOff"}]}}`, "CrashLoopBackOff", false},
	} {
		t.Run(tc.kind+tc.want, func(t *testing.T) {
			plan := diagnosticPlan{Kind: tc.kind, Target: Target{Namespace: "apps", Kind: "Pod", Name: "api", Container: "app"}, Calls: []ToolCall{{ID: "one", Function: ToolCallFunction{Name: "describe_resource", Arguments: "{}"}}}}
			definitions := []ToolDefinition{{Function: ToolFunction{Name: "describe_resource"}}}
			calls := 0
			step := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
				calls++
				return completedTool(ToolResult{Name: call.Function.Name, Content: tc.content}), nil
			}
			got, err := executeDiagnosticPlan(context.Background(), plan, QueryClassification{}, defaultTestBudget(), time.Now(), definitions, step)
			if err != nil || calls != 1 || got.Budget.RoundsUsed != 0 || (got.Budget.Outcome == "answered") != tc.answered || !strings.Contains(got.Answer, tc.want) {
				t.Fatalf("unexpected diagnostic: %+v err=%v", got, err)
			}
		})
	}
}

func TestDiagnosticMissingEvidenceCannotConfirmCause(t *testing.T) {
	plan := diagnosticPlan{Kind: "service_unavailable", Target: Target{Namespace: "apps", Kind: "Service", Name: "api"}, Calls: []ToolCall{{Function: ToolCallFunction{Name: "get_service_dependencies"}}}}
	definitions := []ToolDefinition{{Function: ToolFunction{Name: "get_service_dependencies"}}}
	step := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		return completedTool(ToolResult{Name: call.Function.Name, Outcome: EvidenceForbidden, Error: "forbidden", Content: `{"ok":false}`}), nil
	}
	got, err := executeDiagnosticPlan(context.Background(), plan, QueryClassification{}, defaultTestBudget(), time.Now(), definitions, step)
	if err != nil || got.Budget.Outcome != "inconclusive" || len(got.ToolsUsed) != 0 || !strings.Contains(got.Answer, "forbidden") || !strings.Contains(got.Answer, "could not be established") {
		t.Fatalf("missing evidence treated as success: %+v err=%v", got, err)
	}
}
