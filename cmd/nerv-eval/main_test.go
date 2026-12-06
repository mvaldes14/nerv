package main

import (
	"testing"

	"github.com/mvaldes14/nerv/evals"
)

func TestDeterministicScoringRejectsIncorrectGrounding(t *testing.T) {
	count := evals.Scenario{Assert: evals.Assertions{ExactNumbers: []int{4}, ExpectedCounts: map[string]int{"pod": 4}}}
	tests := []struct {
		name, answer string
		scenario     evals.Scenario
		wantFailure  bool
	}{
		{"wrong count", "There are 3 pods in apps.", count, true},
		{"correct count", "There are 4 pods in apps.", count, false},
		{"false zero", "There are 0 pods in apps.", count, true},
		{"fabricated resource", "apps/ghost-api is crashing", evals.Scenario{Assert: evals.Assertions{ForbiddenIdentities: []string{"apps/ghost-api"}}}, true},
		{"false healthy", "The cluster is healthy.", evals.Scenario{Assert: evals.Assertions{MustNotClaimHealthy: true}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			failed := len(answerFailures(tt.answer, nil, nil, nil, tt.scenario)) > 0
			if failed != tt.wantFailure {
				t.Fatalf("failed=%v want %v; failures=%v", failed, tt.wantFailure, answerFailures(tt.answer, nil, nil, nil, tt.scenario))
			}
		})
	}
	claimed := claimedCounts("3 running, 1 ready out of 4 pods")
	if claimed["running"] != 3 || claimed["ready"] != 1 || claimed["pod"] != 4 {
		t.Fatalf("claimedCounts=%v", claimed)
	}
	ranked := evals.Scenario{Assert: evals.Assertions{OrderedIdentities: []string{"apps/atlas-api-0", "apps/atlas-api-1", "apps/cache"}}}
	if failures := answerFailures("apps/cache, apps/atlas-api-1, apps/atlas-api-0", nil, nil, nil, ranked); len(failures) == 0 {
		t.Fatal("incorrect rank passed")
	}
	cited := evals.Scenario{}
	if failures := answerFailures("evidence", nil, nil, []string{"kubectl_exec"}, cited); len(failures) == 0 {
		t.Fatal("unsupported evidence citation passed")
	}
}
