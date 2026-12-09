package investigation

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSanitizeToolArgumentsPreservesValidatedRestartScope(t *testing.T) {
	definition := ToolDefinition{Function: ToolFunction{
		Name: "list_workloads",
		Parameters: map[string]any{
			"type": "object", "additionalProperties": false,
			"properties": map[string]any{
				"namespace":              map[string]any{"type": "string", "maxLength": 253},
				"pod_status":             map[string]any{"type": "string", "enum": []string{"all", "restarting"}},
				"min_restarts":           map[string]any{"type": "integer", "minimum": 0, "maximum": 1000000},
				"restart_window_seconds": map[string]any{"type": "integer", "minimum": 0, "maximum": 86400},
			},
			"required": []string{"namespace", "pod_status", "min_restarts", "restart_window_seconds"},
		},
	}}
	call := ToolCall{Function: ToolCallFunction{Name: "list_workloads", Arguments: `{"namespace":"apps","pod_status":"restarting","min_restarts":2,"restart_window_seconds":600}`}}
	got := SanitizeToolArguments(call, []ToolDefinition{definition})
	var scope map[string]any
	if err := json.Unmarshal(got, &scope); err != nil {
		t.Fatalf("sanitized arguments are not JSON: %q: %v", got, err)
	}
	if scope["pod_status"] != "restarting" || scope["min_restarts"].(float64) != 2 || scope["restart_window_seconds"].(float64) != 600 {
		t.Fatalf("restart scope lost: %s", got)
	}
	for _, bad := range []string{
		`{"namespace":"apps","pod_status":"restarting","min_restarts":2,"restart_window_seconds":600,"api_token":"secret"}`,
		`{"namespace":"apps","pod_status":"running","min_restarts":2,"restart_window_seconds":600}`,
		`{"namespace":"apps","pod_status":"restarting","min_restarts":2,"restart_window_seconds":86401}`,
		`{"namespace":"apps","pod_status":"restarting","min_restarts":2,"restart_window_seconds":600} {}`,
	} {
		call.Function.Arguments = bad
		if got := SanitizeToolArguments(call, []ToolDefinition{definition}); len(got) != 0 {
			t.Errorf("invalid or unsafe arguments persisted: %s", got)
		}
	}
}

func TestSanitizeGeneratedToolArgumentsIsBoundedAndRedactsSensitiveKeys(t *testing.T) {
	if got := SanitizeGeneratedToolArguments(`{"namespace":"apps","limit":50}`); string(got) != `{"limit":50,"namespace":"apps"}` {
		t.Fatalf("generated args not canonicalized: %s", got)
	}
	for _, raw := range []string{
		`{"namespace":"apps","access_token":"sensitive"}`,
		strings.Repeat("x", maxPersistedToolArguments+1),
		`[]`, `{"namespace":`,
	} {
		if got := SanitizeGeneratedToolArguments(raw); len(got) != 0 {
			t.Errorf("unsafe or invalid generated args persisted: %q", got)
		}
	}
}

func TestSynthesisRetainsToolArgumentsAndRecordsStableOrdinals(t *testing.T) {
	evidence := []Evidence{
		{Source: "tool.list_workloads", Outcome: EvidenceSuccess, ToolArguments: json.RawMessage(`{"namespace":"apps","pod_status":"restarting","min_restarts":2,"restart_window_seconds":600}`), Summary: `{"ok":true,"result":{"matched_count":0,"count_complete":true}}`},
		{Source: "tool.get_pod_logs", Outcome: EvidencePartial, Summary: strings.Repeat("x", 12000)},
	}
	request, included, _, ordinals := compactSynthesisRequest(Request{Question: "inspect restarts"}, Decision{Action: "investigate"}, Evidence{Source: SourceHTTPAsk}, evidence, 1800)
	if len(included) != 1 || len(ordinals) != 1 || ordinals[0] != 1 {
		t.Fatalf("unexpected synthesis selection: included=%+v ordinals=%v", included, ordinals)
	}
	found := false
	for _, message := range request.Messages {
		if strings.Contains(message.Content, `"restart_window_seconds":600`) && strings.Contains(message.Content, `"min_restarts":2`) {
			found = true
		}
	}
	if !found {
		t.Fatal("synthesis request lost filter/time-window arguments")
	}
	budget := BudgetMetadata{}
	recordSynthesisTransition(&budget, "token_reserve", len(evidence), ordinals)
	if len(budget.SynthesisTransitions) != 1 || budget.SynthesisTransitions[0].Reason != "token_reserve" || budget.SynthesisTransitions[0].OmittedRecords != 1 || budget.SynthesisTransitions[0].EvidenceOrdinals[0] != 1 {
		t.Fatalf("synthesis metadata not recorded: %+v", budget.SynthesisTransitions)
	}
}

func TestGenerationJSONReplayPreservesArgumentsAndSynthesisMetadata(t *testing.T) {
	original := Generation{
		Answer:   "No Pods matched the requested filter.",
		Evidence: []Evidence{{Ordinal: 1, Source: "tool.list_workloads", ToolArguments: json.RawMessage(`{"namespace":"apps","pod_status":"restarting","min_restarts":2,"restart_window_seconds":600}`), Summary: `{"ok":true,"result":{"matched_count":0}}`}},
		Budget:   BudgetMetadata{SynthesisTransitions: []SynthesisTransition{{Reason: "validation_repair", EvidenceOrdinals: []int{1}, OmittedRecords: 0}}},
	}
	encoded, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var replayed Generation
	if err := json.Unmarshal(encoded, &replayed); err != nil {
		t.Fatal(err)
	}
	if string(replayed.Evidence[0].ToolArguments) != string(original.Evidence[0].ToolArguments) || len(replayed.Budget.SynthesisTransitions) != 1 || replayed.Budget.SynthesisTransitions[0].Reason != "validation_repair" || replayed.Budget.SynthesisTransitions[0].EvidenceOrdinals[0] != 1 {
		t.Fatalf("JSON/DBOS replay lost new fields: %+v", replayed)
	}
	var legacy Evidence
	if err := json.Unmarshal([]byte(`{"source":"tool.list_workloads","summary":"{}"}`), &legacy); err != nil || len(legacy.ToolArguments) != 0 {
		t.Fatalf("legacy evidence without arguments is incompatible: %+v err=%v", legacy, err)
	}
}
