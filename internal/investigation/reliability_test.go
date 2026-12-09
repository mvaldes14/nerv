package investigation

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"
)

func TestQualityReviewToolSelectionSurvivesDurableEncoding(t *testing.T) {
	original := QualityReview{Gap: "unanswered_question", RequiredTool: "get_resource_utilization", ToolSelectionProvided: true}
	encoded, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var restored QualityReview
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.RequiredTool != original.RequiredTool || !restored.ToolSelectionProvided {
		t.Fatalf("quality tool plan lost in serialization: original=%+v restored=%+v", original, restored)
	}
}

func TestResourceQuestionRecoversAfterWrongFirstTool(t *testing.T) {
	for _, ignoreEvidenceRequest := range []bool{false, true} {
		t.Run(map[bool]string{false: "recovers", true: "paraphrase_is_not_progress"}[ignoreEvidenceRequest], func(t *testing.T) {
			service := &Service{tools: markerToolExecutor{}}
			state := testAgentState(defaultTestBudget())
			state.Budget.MaxRounds = 6
			state.Definitions = append(state.Definitions, ToolDefinition{Type: "function", Function: ToolFunction{Name: "get_resource_utilization", Description: "Current CPU and memory metrics"}})
			partial := `{"answer":"The cluster contains 144 Pods; utilization remains undetermined.","confidence":"unknown","uncertainty":["No metrics collected"],"recommended_action":"Collect utilization.","evidence_used":["list_workloads"]}`
			model := func(_ context.Context, round int, _ time.Duration, req AgentRequest) (AgentResponse, error) {
				message := AgentMessage{Role: "assistant"}
				switch round {
				case 1:
					message.ToolCalls = []ToolCall{{ID: "list", Type: "function", Function: ToolCallFunction{Name: "list_workloads", Arguments: `{}`}}}
				case 2:
					message.Content = "Collection complete."
				case 3:
					message.Content = partial
				case 4:
					choice, ok := req.ToolChoice.(map[string]any)
					function, functionOK := choice["function"].(map[string]any)
					if !ok || !functionOK || function["name"] != "get_resource_utilization" {
						t.Fatalf("tool choice=%v; require get_resource_utilization", req.ToolChoice)
					}
					if ignoreEvidenceRequest {
						message.Content = strings.Replace(partial, "contains", "has", 1)
					} else {
						message.ToolCalls = []ToolCall{{ID: "metrics", Type: "function", Function: ToolCallFunction{Name: "get_resource_utilization", Arguments: `{}`}}}
					}
				case 5:
					message.Content = "Collection complete."
				case 6:
					message.Content = `{"answer":"Pod worker uses the most observed CPU: 500 millicores; memory: 128 MiB.","confidence":"high","uncertainty":["Point-in-time sample"],"recommended_action":"Monitor usage before changing requests.","evidence_used":["get_resource_utilization"]}`
				default:
					t.Fatal("exceeded round budget")
				}
				return AgentResponse{Message: message, Usage: TokenUsage{TotalTokens: 100}}, nil
			}
			tool := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
				content := `{"matched_count":144}`
				if call.Function.Name == "get_resource_utilization" {
					content = `{"kind":"Pod","namespace":"apps","name":"worker","cpu_millicores":500,"memory_bytes":134217728}`
				}
				return completedTool(ToolResult{CallID: call.ID, Name: call.Function.Name, Content: content}), nil
			}
			review := func(_ context.Context, _ int, candidate QualityCandidate) (QualityReview, error) {
				if len(candidate.ToolsUsed) == 1 {
					return QualityReview{Accepted: false, Gap: "unanswered_question", RequiredTool: "get_resource_utilization", ToolSelectionProvided: true, Feedback: "Collect actual utilization, not Pod count."}, nil
				}
				return QualityReview{Accepted: true, Gap: "none"}, nil
			}
			got, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "Whats the pod that is using the most resources?"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk}, state, model, tool, review)
			if err != nil {
				t.Fatal(err)
			}
			if ignoreEvidenceRequest {
				if got.Budget.StopReason != "no_progress" || got.Budget.QualityReviews != 1 {
					t.Fatalf("paraphrase bypassed evidence requirement: %+v", got.Budget)
				}
			} else if got.Budget.Outcome != "answered" || got.Budget.RoundsUsed != 6 || len(got.ToolsUsed) != 2 || got.Budget.QualityRejections != 1 {
				t.Fatalf("recovery failed: %+v", got)
			}
		})
	}
}

// Exercise complete loop transitions, not just parser acceptance.
func TestExplicitReviewerRequestExecutesMetricsAfterConditionalFinding(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}}
	state := testAgentState(defaultTestBudget())
	state.Budget.MaxRounds = 6
	state.Definitions = append(state.Definitions, ToolDefinition{Type: "function", Function: ToolFunction{Name: "get_resource_utilization", Description: "Measure current Pod CPU and memory usage"}})
	var rounds []AgentRequest
	model := func(_ context.Context, round int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		rounds = append(rounds, request)
		switch round {
		case 1:
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "inventory", Type: "function", Function: ToolCallFunction{Name: "list_workloads", Arguments: `{}`}}}}, Usage: TokenUsage{TotalTokens: 10}}, nil
		case 2:
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: "Collection complete."}, Usage: TokenUsage{TotalTokens: 10}}, nil
		case 3:
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"Workload count is not resource usage.","confidence":"medium","uncertainty":["CPU and memory have not been measured."],"recommended_action":"Use get_resource_utilization to measure current CPU and memory.","evidence_used":["list_workloads"]}`}, Usage: TokenUsage{TotalTokens: 10}}, nil
		case 4:
			choice, ok := request.ToolChoice.(map[string]any)
			function, functionOK := choice["function"].(map[string]any)
			if !ok || !functionOK || function["name"] != "get_resource_utilization" {
				t.Fatalf("tool choice=%v; require get_resource_utilization; messages=%+v", request.ToolChoice, request.Messages)
			}
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "metrics", Type: "function", Function: ToolCallFunction{Name: "get_resource_utilization", Arguments: `{}`}}}}, Usage: TokenUsage{TotalTokens: 10}}, nil
		case 5:
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: "Collection complete."}, Usage: TokenUsage{TotalTokens: 10}}, nil
		case 6:
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"The metrics sample identifies worker as the highest CPU consumer.","confidence":"high","uncertainty":["This is a point-in-time sample."],"recommended_action":"Review the workload's CPU requests before changing them.","evidence_used":["get_resource_utilization"]}`}, Usage: TokenUsage{TotalTokens: 10}}, nil
		default:
			t.Fatalf("unexpected round %d", round)
			return AgentResponse{}, nil
		}
	}
	toolExecutions := 0
	tool := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		toolExecutions++
		content := `{"matched_count":250,"count_complete":true}`
		if call.Function.Name == "get_resource_utilization" {
			content = `{"pod_leaders":{"cpu":[{"name":"worker","usage":500}],"memory":[{"name":"worker","usage":134217728}],"complete":true}}`
		}
		return completedTool(ToolResult{CallID: call.ID, Name: call.Function.Name, Content: content}), nil
	}
	reviews := 0
	review := func(_ context.Context, _ int, candidate QualityCandidate) (QualityReview, error) {
		reviews++
		if reviews == 1 {
			if len(candidate.ToolsUsed) != 1 || !strings.Contains(candidate.RecommendedAction, "get_resource_utilization") {
				t.Fatalf("conditional finding should reach reviewer without forcing tools: %+v", candidate)
			}
			return QualityReview{Accepted: false, Gap: "insufficient_evidence", RequiredTool: "get_resource_utilization", ToolSelectionProvided: true}, nil
		}
		if len(candidate.ToolsUsed) != 2 || len(candidate.Evidence) != 3 {
			t.Fatalf("reviewer-requested evidence missing: %+v", candidate)
		}
		return QualityReview{Accepted: true, Gap: "none"}, nil
	}
	got, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "Whats the pod that is using the most resources?"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk, Summary: "resource question"}, state, model, tool, review)
	if err != nil {
		t.Fatal(err)
	}
	if got.Budget.Outcome != "answered" || got.Budget.RoundsUsed != 6 || toolExecutions != 2 || reviews != 2 || len(got.Evidence) != 2 {
		t.Fatalf("resource workflow failed: finding=%+v tools=%d reviews=%d", got, toolExecutions, reviews)
	}
}

func TestResourceUsageRetryRejectsUnrelatedTool(t *testing.T) {
	service := &Service{tools: markerToolExecutor{}}
	state := testAgentState(defaultTestBudget())
	state.Budget.MaxRounds = 6
	state.Definitions = append(state.Definitions, ToolDefinition{Type: "function", Function: ToolFunction{Name: "get_resource_utilization", Description: "Current CPU and memory metrics"}})
	toolExecutions := 0
	model := func(_ context.Context, round int, _ time.Duration, request AgentRequest) (AgentResponse, error) {
		switch round {
		case 1:
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "list", Type: "function", Function: ToolCallFunction{Name: "list_workloads", Arguments: `{}`}}}}, Usage: TokenUsage{TotalTokens: 10}}, nil
		case 2:
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: "Collection complete."}, Usage: TokenUsage{TotalTokens: 10}}, nil
		case 3:
			return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"Workload count is unknown; usage was not measured.","confidence":"unknown","uncertainty":["No metrics collected"],"recommended_action":"Collect resource utilization.","evidence_used":["list_workloads"]}`}, Usage: TokenUsage{TotalTokens: 10}}, nil
		case 4:
			choice, ok := request.ToolChoice.(map[string]any)
			function, functionOK := choice["function"].(map[string]any)
			if !ok || !functionOK || function["name"] != "get_resource_utilization" {
				t.Fatalf("tool choice=%v; require get_resource_utilization", request.ToolChoice)
			}
			return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "wrong", Type: "function", Function: ToolCallFunction{Name: "list_workloads", Arguments: `{}`}}}}, Usage: TokenUsage{TotalTokens: 10}}, nil
		default:
			t.Fatalf("unexpected model round %d", round)
			return AgentResponse{}, nil
		}
	}
	tool := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		toolExecutions++
		return completedTool(ToolResult{CallID: call.ID, Name: call.Function.Name, Content: `{"matched_count":0}`}), nil
	}
	review := func(_ context.Context, _ int, _ QualityCandidate) (QualityReview, error) {
		return QualityReview{Accepted: false, Gap: "unanswered_question", RequiredTool: "get_resource_utilization", ToolSelectionProvided: true}, nil
	}
	got, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "Which pod uses the most resources?"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk}, state, model, tool, review)
	if err != nil {
		t.Fatal(err)
	}
	if got.Budget.StopReason != "required_tool_not_called" || toolExecutions != 1 {
		t.Fatalf("unrelated retry was not rejected: stop=%q toolExecutions=%d", got.Budget.StopReason, toolExecutions)
	}
}

func TestReliabilityFailurePaths(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"model failure", "model_error"},
		{"review failure", "quality_review_error"},
		{"repeated rejection", "no_progress"},
		{"truncated evidence", "no_progress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := &Service{tools: markerToolExecutor{}}
			state := testAgentState(defaultTestBudget())
			content := `{"ok":true,"result":{"matched_count":144}}`
			if tc.name == "truncated evidence" {
				content = strings.Repeat("x", state.Budget.MaxEvidenceBytes+1)
			}
			model := func(_ context.Context, round int, _ time.Duration, _ AgentRequest) (AgentResponse, error) {
				if round == 1 {
					return AgentResponse{Message: AgentMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "one", Type: "function", Function: ToolCallFunction{Name: "list_workloads", Arguments: `{}`}}}}, Usage: TokenUsage{TotalTokens: 10}}, nil
				}
				if tc.name == "model failure" {
					return AgentResponse{}, errors.New("provider unavailable")
				}
				return AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{"answer":"There are 144 Pods. Resource usage is not established.","confidence":"unknown","uncertainty":["Usage not checked"],"recommended_action":"Collect utilization.","evidence_used":["list_workloads"]}`}, Usage: TokenUsage{TotalTokens: 10}}, nil
			}
			tool := func(_ context.Context, _ int, _ time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
				return completedTool(ToolResult{CallID: call.ID, Name: call.Function.Name, Content: content}), nil
			}
			reviews := 0
			review := func(ctx context.Context, _ int, candidate QualityCandidate) (QualityReview, error) {
				reviews++
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("review lacks deadline")
				}
				if len(candidate.AvailableTools) != 1 || len(candidate.Evidence) != 2 {
					t.Fatalf("missing review context: %+v", candidate)
				}
				if tc.name == "review failure" {
					return QualityReview{}, errors.New("gateway unavailable")
				}
				return QualityReview{Accepted: false, Feedback: "Question unanswered"}, nil
			}
			got, err := service.runAgentLoopWithSteps(context.Background(), Request{Question: "Whats the pod that is using the most resources?"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk, Summary: "resource question"}, state, model, tool, review)
			if err != nil {
				t.Fatal(err)
			}
			if got.Budget.StopReason != tc.want {
				t.Fatalf("stop=%q want=%q", got.Budget.StopReason, tc.want)
			}
			if len(got.Evidence) != 1 || got.Budget.TotalTokens == 0 {
				t.Fatalf("lost partial evidence/accounting: %+v", got)
			}
			if tc.name == "truncated evidence" && (len(got.ToolsUsed) != 0 || reviews != 0) {
				t.Fatal("truncated evidence counted as successful or sent for acceptance")
			}
		})
	}
}
