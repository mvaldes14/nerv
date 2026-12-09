package investigation

import (
	"context"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"
	"github.com/google/uuid"
)

var generationReplayExecutions atomic.Int32

func generationReplayWorkflow(_ dbos.Context, input Generation) (Generation, error) {
	generationReplayExecutions.Add(1)
	return input, nil
}

// Set NERV_TEST_DBOS_DATABASE_URL to an isolated PostgreSQL database. This
// checks DBOS result serialization and duplicate-workflow replay/idempotency.
func TestGenerationDBOSPersistenceAndReplay(t *testing.T) {
	databaseURL := os.Getenv("NERV_TEST_DBOS_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("NERV_TEST_DBOS_DATABASE_URL is not set")
	}
	workflowID := "generation-replay-" + uuid.NewString()
	original := Generation{
		Answer:   "No Pods matched the requested filter.",
		Evidence: []Evidence{{Ordinal: 1, Source: "tool.list_workloads", ToolArguments: []byte(`{"namespace":"apps","pod_status":"restarting","min_restarts":2,"restart_window_seconds":600}`), Summary: `{"ok":true,"result":{"matched_count":0}}`}},
		Budget:   BudgetMetadata{SynthesisTransitions: []SynthesisTransition{{Reason: "token_reserve", EvidenceOrdinals: []int{1}, OmittedRecords: 1}}},
	}
	generationReplayExecutions.Store(0)
	newDBOS := func() dbos.Context {
		db, err := dbos.NewContext(context.Background(), dbos.Config{DatabaseURL: databaseURL, AppName: "nerv-generation-replay-test"})
		if err != nil {
			t.Fatal(err)
		}
		dbos.RegisterWorkflow(db, generationReplayWorkflow, dbos.WithWorkflowName("nerv.test.generation-replay"))
		if err := dbos.Launch(db); err != nil {
			t.Fatal(err)
		}
		return db
	}
	first := newDBOS()
	handle, err := dbos.RunWorkflow(first, generationReplayWorkflow, original, dbos.WithWorkflowID(workflowID))
	if err != nil {
		dbos.Shutdown(first, 10*time.Second)
		t.Fatal(err)
	}
	persisted, err := handle.GetResult()
	dbos.Shutdown(first, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	assertReplayGeneration(t, original, persisted)

	second := newDBOS()
	defer dbos.Shutdown(second, 10*time.Second)
	changed := Generation{Answer: "must not replace persisted result"}
	replayedHandle, err := dbos.RunWorkflow(second, generationReplayWorkflow, changed, dbos.WithWorkflowID(workflowID))
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := replayedHandle.GetResult()
	if err != nil {
		t.Fatal(err)
	}
	assertReplayGeneration(t, original, replayed)
	if got := generationReplayExecutions.Load(); got != 1 {
		t.Fatalf("completed workflow re-executed during replay: executions=%d", got)
	}
}

func assertReplayGeneration(t *testing.T, want, got Generation) {
	t.Helper()
	if got.Answer != want.Answer || len(got.Evidence) != 1 || got.Evidence[0].Ordinal != 1 || string(got.Evidence[0].ToolArguments) != string(want.Evidence[0].ToolArguments) || len(got.Budget.SynthesisTransitions) != 1 {
		t.Fatalf("DBOS result replay lost generation data: %+v", got)
	}
	transition := got.Budget.SynthesisTransitions[0]
	if transition.Reason != "token_reserve" || transition.OmittedRecords != 1 || len(transition.EvidenceOrdinals) != 1 || transition.EvidenceOrdinals[0] != 1 {
		t.Fatalf("DBOS result replay lost synthesis metadata: %+v", transition)
	}
}
