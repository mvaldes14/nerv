package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mvaldes14/nerv/internal/investigation"
	"github.com/mvaldes14/nerv/internal/remediation"
)

func openIntegrationPostgres(t *testing.T) *Postgres {
	t.Helper()
	databaseURL := os.Getenv("NERV_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("NERV_TEST_DATABASE_URL is not set")
	}
	postgres, err := Open(context.Background(), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(postgres.Close)
	if _, err := postgres.pool.Exec(context.Background(), `TRUNCATE nerv.detector_silence, nerv.investigation_admission_leases, nerv.investigation_rate_windows, nerv.notification_batch_items, nerv.notification_batches, nerv.notification_attempts, nerv.evidence, nerv.findings, nerv.incident_correlations, nerv.incidents CASCADE`); err != nil {
		t.Fatal(err)
	}
	return postgres
}

func createCompletedIncident(t *testing.T, postgres *Postgres, incidentID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := postgres.pool.Exec(ctx, `INSERT INTO nerv.incidents (id, workflow_id, source, question, status) VALUES ($1, $2, $3, 'test', 'completed')`, incidentID, "workflow-"+incidentID, investigation.SourceHTTPAsk); err != nil {
		t.Fatal(err)
	}
	if _, err := postgres.pool.Exec(ctx, `INSERT INTO nerv.evidence (incident_id, ordinal, source, summary) VALUES ($1, 0, 'tool.describe_resource', 'replicas=2'), ($1, 1, 'tool.get_resource_utilization', 'cpu=95%')`, incidentID); err != nil {
		t.Fatal(err)
	}
	if _, err := postgres.pool.Exec(ctx, `INSERT INTO nerv.findings (incident_id, workflow_id, answer, decision, tools_used, created_at) VALUES ($1, $2, 'scale may help', '{}'::jsonb, '["get_cluster_health"]'::jsonb, now())`, incidentID, "workflow-"+incidentID); err != nil {
		t.Fatal(err)
	}
}

func TestInvestigationListCategoriesFilterBeforePagination(t *testing.T) {
	p := openIntegrationPostgres(t)
	ctx := context.Background()
	createCompletedIncident(t, p, "manual-http")
	_, err := p.pool.Exec(ctx, `
UPDATE nerv.incidents SET created_at = now() - interval '5 minutes', target = '{"namespace":"apps","name":"checkout"}' WHERE id = 'manual-http';
UPDATE nerv.findings SET confidence = 'high' WHERE incident_id = 'manual-http';
INSERT INTO nerv.incidents (id, workflow_id, source, question, status, created_at) VALUES
	('manual-cli', 'cli-workflow', 'cli', 'CLI question', 'running', now() - interval '2 minutes'),
	('alert', 'alert-workflow', 'http.alert', 'Alert question', 'completed', now() - interval '3 minutes'),
	('detector', 'detector-workflow', 'kubernetes.detector', 'Detected failure', 'running', now() - interval '1 minute'),
	('other', 'other-workflow', 'event.other', 'Event question', 'failed', now())`)
	if err != nil {
		t.Fatal(err)
	}

	detail, err := p.GetInvestigation(ctx, "manual-cli")
	if err != nil || detail.Incident.Target != nil {
		t.Fatalf("untargeted CLI detail = %+v, err = %v", detail, err)
	}

	for _, tt := range []struct {
		name       string
		filter     investigation.IncidentFilter
		ids        []string
		hasMore    bool
		confidence string
	}{
		{"manual first page", investigation.IncidentFilter{Category: investigation.IncidentCategoryManual, Limit: 1}, []string{"manual-cli"}, true, ""},
		{"manual second page", investigation.IncidentFilter{Category: investigation.IncidentCategoryManual, Limit: 1, Offset: 1}, []string{"manual-http"}, false, "high"},
		{"manual workload and status", investigation.IncidentFilter{Category: investigation.IncidentCategoryManual, Limit: 10, Status: "completed", Namespace: "apps", Workload: "checkout"}, []string{"manual-http"}, false, "high"},
		{"operational", investigation.IncidentFilter{Category: investigation.IncidentCategoryOperational, Limit: 10}, []string{"other", "detector", "alert"}, false, ""},
		{"operational exact source", investigation.IncidentFilter{Category: investigation.IncidentCategoryOperational, Limit: 10, Source: "http.alert"}, []string{"alert"}, false, ""},
		{"uncategorized client", investigation.IncidentFilter{Limit: 10}, []string{"other", "detector", "manual-cli", "alert", "manual-http"}, false, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			page, err := p.ListIncidents(ctx, tt.filter)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, item := range page.Items {
				ids = append(ids, item.ID)
			}
			if !reflect.DeepEqual(ids, tt.ids) || page.HasMore != tt.hasMore || page.Items[0].Confidence != tt.confidence {
				t.Fatalf("unexpected page: %+v", page)
			}
		})
	}
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func remediationServiceForTest(t *testing.T, postgres *Postgres) *remediation.Service {
	t.Helper()
	service, err := remediation.NewService(remediation.Config{
		Repository: "mvaldes14/k8s-apps",
		Targets: []remediation.Target{{
			ID: "checkout", Path: "apps/checkout/deployment.yaml",
			Resource: remediation.Resource{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "apps", Name: "checkout"},
		}},
	}, postgres)
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func remediationRequestForTest() remediation.CreateRequest {
	expected, desired := 2, 4
	return remediation.CreateRequest{
		ActionKind: remediation.ActionSetWorkloadReplicas,
		TargetID:   "checkout", Expected: remediation.ReplicaInput{Replicas: &expected}, Desired: remediation.ReplicaInput{Replicas: &desired},
		Summary: "Scale checkout", Rationale: "Sustained load", Risk: remediation.RiskInput{Level: "medium", Detail: "Resource use"},
		EvidenceOrdinals: []int{0, 1}, TTLSeconds: 600,
	}
}

func TestEvidenceArgumentsAndSynthesisMetadataPersistWithLegacyRows(t *testing.T) {
	postgres := openIntegrationPostgres(t)
	ctx := context.Background()
	incidentID := uuid.NewString()
	workflowID := "workflow-" + incidentID
	req := investigation.Request{ID: incidentID, Question: "Inspect recent restarts", Source: investigation.SourceHTTPAsk}
	if err := postgres.SaveIncident(ctx, workflowID, req, "completed"); err != nil {
		t.Fatal(err)
	}
	arguments := json.RawMessage(`{"namespace":"apps","pod_status":"restarting","min_restarts":2,"restart_window_seconds":600}`)
	if err := postgres.SaveEvidence(ctx, incidentID, []investigation.Evidence{
		{Source: investigation.SourceHTTPAsk, Summary: "Inspect recent restarts"},
		{Ordinal: 1, Source: "tool.list_workloads", Summary: `{"ok":true,"result":{"matched_count":0}}`, ToolArguments: arguments, Scope: "apps", HTTPStatus: 200},
		{Ordinal: 2, Source: "tool.get_cluster_health", Summary: `{"ok":true,"result":{"pods":2}}`},
	}); err != nil {
		t.Fatal(err)
	}
	finding := investigation.Finding{
		ID: incidentID, WorkflowID: workflowID, Answer: "No Pods matched the requested filter.",
		Decision: investigation.Decision{Action: "investigate"}, Confidence: "unknown", CreatedAt: time.Now().UTC(),
		ToolsUsed: []string{"list_workloads"}, AttemptedTools: []string{"list_workloads", "get_pods"},
		Budget: investigation.BudgetMetadata{SynthesisTransitions: []investigation.SynthesisTransition{{Reason: "token_reserve", EvidenceOrdinals: []int{1}, OmittedRecords: 1}}},
	}
	if err := postgres.SaveFinding(ctx, finding); err != nil {
		t.Fatal(err)
	}
	got, err := postgres.GetInvestigation(ctx, incidentID)
	if err != nil {
		t.Fatal(err)
	}
	var gotArguments, wantArguments map[string]any
	if len(got.Evidence) == 3 {
		_ = json.Unmarshal(got.Evidence[1].ToolArguments, &gotArguments)
		_ = json.Unmarshal(arguments, &wantArguments)
	}
	if len(got.Evidence) != 3 || got.Evidence[0].Ordinal != 0 || got.Evidence[1].Ordinal != 1 || !reflect.DeepEqual(gotArguments, wantArguments) || len(got.Evidence[0].ToolArguments) != 0 || len(got.Evidence[2].ToolArguments) != 0 {
		t.Fatalf("evidence argument persistence or legacy compatibility failed: %+v", got.Evidence)
	}
	if got.Finding == nil || len(got.Finding.Budget.SynthesisTransitions) != 1 {
		t.Fatalf("synthesis metadata missing after PostgreSQL read: %+v", got.Finding)
	}
	transition := got.Finding.Budget.SynthesisTransitions[0]
	if transition.Reason != "token_reserve" || transition.OmittedRecords != 1 || len(transition.EvidenceOrdinals) != 1 || transition.EvidenceOrdinals[0] != 1 {
		t.Fatalf("synthesis metadata changed in PostgreSQL: %+v", transition)
	}
	if !reflect.DeepEqual(got.Finding.ToolsUsed, finding.ToolsUsed) || len(got.Finding.AttemptedTools) != 0 || got.Evidence[1].HTTPStatus != 0 || got.Evidence[1].Scope != "" {
		t.Fatalf("unexpected PostgreSQL execution fields: finding=%+v, evidence=%+v", got.Finding, got.Evidence[1])
	}

	// Historical rows can have sparse budgets; the snapshot must not fill in absent fields.
	if _, err := postgres.pool.Exec(ctx, `UPDATE nerv.findings SET budget = '{"total_tokens":9}' WHERE incident_id = $1`, incidentID); err != nil {
		t.Fatal(err)
	}
	got, err = postgres.GetInvestigation(ctx, incidentID)
	if err != nil {
		t.Fatal(err)
	}
	var budget map[string]int
	if err := json.Unmarshal(got.PersistedBudget, &budget); err != nil || !reflect.DeepEqual(budget, map[string]int{"total_tokens": 9}) {
		t.Fatalf("sparse budget snapshot changed: %s, %v", got.PersistedBudget, err)
	}
}

func TestRemediationProposalRequiresCompletedIncidentAndValidEvidence(t *testing.T) {
	postgres := openIntegrationPostgres(t)
	service := remediationServiceForTest(t, postgres)
	ctx := context.Background()

	runningID := uuid.NewString()
	if _, err := postgres.pool.Exec(ctx, `INSERT INTO nerv.incidents (id, workflow_id, source, question, status) VALUES ($1, $2, $3, 'test', 'running')`, runningID, "workflow-"+runningID, investigation.SourceHTTPAsk); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Create(ctx, runningID, remediationRequestForTest()); !errors.Is(err, remediation.ErrConflict) {
		t.Fatalf("running incident error = %v", err)
	}

	unverifiedID := uuid.NewString()
	if _, err := postgres.pool.Exec(ctx, `INSERT INTO nerv.incidents (id, workflow_id, source, question, status) VALUES ($1, $2, $3, 'advisory only', 'completed')`, unverifiedID, "workflow-"+unverifiedID, investigation.SourceHTTPAsk); err != nil {
		t.Fatal(err)
	}
	if _, err := postgres.pool.Exec(ctx, `INSERT INTO nerv.findings (incident_id, workflow_id, answer, decision, created_at) VALUES ($1, $2, 'Advisory answer without observed evidence', '{}'::jsonb, now())`, unverifiedID, "workflow-"+unverifiedID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Create(ctx, unverifiedID, remediationRequestForTest()); !errors.Is(err, remediation.ErrConflict) {
		t.Fatalf("unverified incident error = %v", err)
	}

	completedID := uuid.NewString()
	createCompletedIncident(t, postgres, completedID)
	req := remediationRequestForTest()
	req.EvidenceOrdinals = []int{99}
	_, err := service.Create(ctx, completedID, req)
	var validation *remediation.ValidationError
	if !errors.As(err, &validation) {
		t.Fatalf("invalid evidence error = %v", err)
	}
}

func TestNotificationBatchBoundsDelayAndReelectsTerminalLeader(t *testing.T) {
	postgres := openIntegrationPostgres(t)
	ctx := context.Background()
	firstID, secondID := uuid.NewString(), uuid.NewString()
	for _, id := range []string{firstID, secondID} {
		if _, err := postgres.pool.Exec(ctx, `INSERT INTO nerv.incidents (id, workflow_id, source, question, status) VALUES ($1, $2, $3, 'test', 'running')`, id, "workflow-"+id, investigation.SourceKubernetesDetector); err != nil {
			t.Fatal(err)
		}
	}
	batchID, leader, err := postgres.QueueNotificationBatch(ctx, firstID, "gotify", time.Second)
	if err != nil || !leader {
		t.Fatalf("first queue = batch %q leader %v err %v", batchID, leader, err)
	}
	if _, err := postgres.pool.Exec(ctx, `UPDATE nerv.notification_batches SET created_at = now() - interval '10 seconds' WHERE id = $1`, batchID); err != nil {
		t.Fatal(err)
	}
	if _, err := postgres.pool.Exec(ctx, `UPDATE nerv.incidents SET status = 'failed' WHERE id = $1`, firstID); err != nil {
		t.Fatal(err)
	}
	secondBatchID, secondLeader, err := postgres.QueueNotificationBatch(ctx, secondID, "gotify", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if secondBatchID != batchID || !secondLeader {
		t.Fatalf("second queue = batch %q leader %v, want batch %q elected leader", secondBatchID, secondLeader, batchID)
	}
	var leaderID string
	var dueAt, createdAt time.Time
	if err := postgres.pool.QueryRow(ctx, `SELECT leader_incident_id, due_at, created_at FROM nerv.notification_batches WHERE id = $1`, batchID).Scan(&leaderID, &dueAt, &createdAt); err != nil {
		t.Fatal(err)
	}
	if leaderID != secondID {
		t.Fatalf("leader = %q, want %q", leaderID, secondID)
	}
	if dueAt.After(createdAt.Add(5 * time.Second)) {
		t.Fatalf("due_at %s exceeds maximum batch delay from %s", dueAt, createdAt)
	}
}

func TestKubernetesRestartProposalPersistsEqualReplicaState(t *testing.T) {
	postgres := openIntegrationPostgres(t)
	incidentID := uuid.NewString()
	createCompletedIncident(t, postgres, incidentID)
	config, err := remediation.ParseConfig(remediation.ExecutorKubernetes, "", `[{"id":"checkout","resource":{"api_version":"apps/v1","kind":"Deployment","namespace":"apps","name":"checkout"}}]`)
	if err != nil {
		t.Fatal(err)
	}
	service, err := remediation.NewService(config, postgres)
	if err != nil {
		t.Fatal(err)
	}
	expected := 2
	proposal, err := service.Create(context.Background(), incidentID, remediation.CreateRequest{
		ActionKind: remediation.ActionRestartWorkload, TargetID: "checkout",
		Expected: remediation.ReplicaInput{Replicas: &expected}, Summary: "Restart checkout",
		Rationale: "Recover stuck connections", Risk: remediation.RiskInput{Level: "medium", Detail: "Rolling disruption"},
		EvidenceOrdinals: []int{0}, TTLSeconds: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	if proposal.Executor != remediation.ExecutorKubernetes || proposal.ExpectedState.Replicas != proposal.DesiredChange.Replicas || proposal.DesiredChange.RestartToken == "" {
		t.Fatalf("proposal = %+v", proposal)
	}
}

func TestRemediationProposalPersistenceQueryAndStateTransitions(t *testing.T) {
	postgres := openIntegrationPostgres(t)
	incidentID := uuid.NewString()
	createCompletedIncident(t, postgres, incidentID)
	service := remediationServiceForTest(t, postgres)

	created, err := service.Create(context.Background(), incidentID, remediationRequestForTest())
	if err != nil {
		t.Fatal(err)
	}
	if created.Status != remediation.StatusPending || created.Executor != remediation.ExecutorGitOps || len(created.Evidence) != 2 {
		t.Fatalf("created proposal = %+v", created)
	}
	if _, err := postgres.pool.Exec(context.Background(), `UPDATE nerv.evidence SET summary = 'changed after proposal' WHERE incident_id = $1 AND ordinal = 0`, incidentID); err != nil {
		t.Fatal(err)
	}
	got, err := service.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Evidence[0].Summary != "replicas=2" {
		t.Fatalf("evidence snapshot changed: %+v", got.Evidence[0])
	}
	listed, err := service.List(context.Background(), incidentID)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].ID != created.ID {
		t.Fatalf("listed proposals = %+v", listed)
	}
	queued, err := service.ListAll(context.Background(), remediation.StatusPending)
	if err != nil {
		t.Fatal(err)
	}
	if len(queued) != 1 || queued[0].ID != created.ID {
		t.Fatalf("queued proposals = %+v", queued)
	}
	approved, err := service.Approve(context.Background(), created.ID, remediation.DecisionRequest{Actor: "alice", Comment: "reviewed"}, "shared-bearer")
	if err != nil {
		t.Fatal(err)
	}
	if approved.Status != remediation.StatusApproved || approved.DecisionActor != "alice" || approved.DecisionAuthSubject != "shared-bearer" || approved.DecisionAt == nil {
		t.Fatalf("approved proposal = %+v", approved)
	}
	if _, err := service.Reject(context.Background(), created.ID, remediation.DecisionRequest{Actor: "bob"}, "shared-bearer"); !errors.Is(err, remediation.ErrConflict) {
		t.Fatalf("terminal transition error = %v", err)
	}
	submitting, err := postgres.BeginProposalSubmission(context.Background(), created.ID)
	if err != nil || submitting.SubmissionStatus != remediation.SubmissionSubmitting {
		t.Fatalf("begin submission = %+v, %v", submitting, err)
	}
	submitted, err := postgres.CompleteProposalSubmission(context.Background(), created.ID, remediation.SubmissionResult{
		Branch: "nerv/remediation-test", CommitSHA: "abc123", PullRequestNumber: 108, PullRequestURL: "https://github.test/pr/108",
	})
	if err != nil {
		t.Fatal(err)
	}
	if submitted.SubmissionStatus != remediation.SubmissionSubmitted || submitted.VerificationStatus != remediation.VerificationPending || submitted.PullRequestNumber != 108 || submitted.PullRequestURL == "" || submitted.SubmittedAt == nil {
		t.Fatalf("submitted proposal = %+v", submitted)
	}
	closedAt := time.Now().UTC()
	tracked, err := postgres.UpdateProposalPullRequestStatus(context.Background(), created.ID, remediation.PullRequestStatus{State: "closed", ClosedAt: &closedAt})
	if err != nil {
		t.Fatal(err)
	}
	if tracked.PullRequestState != "closed" || tracked.PullRequestMerged || tracked.PullRequestCheckedAt == nil || tracked.PullRequestClosedAt == nil {
		t.Fatalf("tracked proposal = %+v", tracked)
	}
	options, err := postgres.ListIncidentFilterOptions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !containsString(options.Sources, investigation.SourceHTTPAsk) || !containsString(options.Statuses, "completed") {
		t.Fatalf("filter options = %+v", options)
	}
}

func TestRemediationProposalExpiresLazilyAndCannotTransition(t *testing.T) {
	postgres := openIntegrationPostgres(t)
	incidentID := uuid.NewString()
	createCompletedIncident(t, postgres, incidentID)
	service := remediationServiceForTest(t, postgres)
	created, err := service.Create(context.Background(), incidentID, remediationRequestForTest())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := postgres.pool.Exec(context.Background(), `UPDATE nerv.remediation_proposals SET created_at = now() - interval '10 minutes', expires_at = now() - interval '1 second' WHERE id = $1`, created.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Approve(context.Background(), created.ID, remediation.DecisionRequest{Actor: "alice"}, "shared-bearer"); !errors.Is(err, remediation.ErrConflict) {
		t.Fatalf("expired transition error = %v", err)
	}
	got, err := service.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != remediation.StatusExpired {
		t.Fatalf("status = %q, want expired", got.Status)
	}
}

func TestRemediationConcurrentDecisionHasSingleWinner(t *testing.T) {
	postgres := openIntegrationPostgres(t)
	incidentID := uuid.NewString()
	createCompletedIncident(t, postgres, incidentID)
	service := remediationServiceForTest(t, postgres)
	created, err := service.Create(context.Background(), incidentID, remediationRequestForTest())
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errorsCh := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err := service.Approve(context.Background(), created.ID, remediation.DecisionRequest{Actor: "alice"}, "shared-bearer")
		errorsCh <- err
	}()
	go func() {
		defer wg.Done()
		_, err := service.Reject(context.Background(), created.ID, remediation.DecisionRequest{Actor: "bob"}, "shared-bearer")
		errorsCh <- err
	}()
	wg.Wait()
	close(errorsCh)
	wins, conflicts := 0, 0
	for err := range errorsCh {
		switch {
		case err == nil:
			wins++
		case errors.Is(err, remediation.ErrConflict):
			conflicts++
		default:
			t.Fatalf("unexpected decision error: %v", err)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("wins=%d conflicts=%d", wins, conflicts)
	}
}

func TestFailedIncidentReleasesCorrelationForRetry(t *testing.T) {
	postgres := openIntegrationPostgres(t)
	ctx := context.Background()
	incidentID := uuid.NewString()
	workflowID := "workflow-" + incidentID
	if _, err := postgres.pool.Exec(ctx, `INSERT INTO nerv.incidents (id, workflow_id, source, question, status) VALUES ($1, $2, $3, 'test', 'running')`, incidentID, workflowID, investigation.SourceKubernetesDetector); err != nil {
		t.Fatal(err)
	}
	if _, err := postgres.pool.Exec(ctx, `INSERT INTO nerv.incident_correlations (correlation_key, incident_id, active, cooldown_seconds) VALUES ($1, $2, true, 600)`, "correlation-"+incidentID, incidentID); err != nil {
		t.Fatal(err)
	}
	if err := postgres.SetStatus(ctx, incidentID, "failed"); err != nil {
		t.Fatal(err)
	}
	var status string
	var active bool
	var cooldown *time.Time
	if err := postgres.pool.QueryRow(ctx, `
SELECT i.status, c.active, c.cooldown_until
FROM nerv.incidents i
JOIN nerv.incident_correlations c ON c.incident_id = i.id
WHERE i.id = $1`, incidentID).Scan(&status, &active, &cooldown); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || active || cooldown == nil || !cooldown.After(time.Now()) {
		t.Fatalf("status=%q active=%v cooldown=%v", status, active, cooldown)
	}
}

func TestFailRunningInvestigationUpdatesStateAtomically(t *testing.T) {
	postgres := openIntegrationPostgres(t)
	ctx := context.Background()
	incidentID := uuid.NewString()
	workflowID := "workflow-" + incidentID
	if _, err := postgres.pool.Exec(ctx, `INSERT INTO nerv.incidents (id, workflow_id, source, question, status) VALUES ($1, $2, $3, 'test', 'running')`, incidentID, workflowID, investigation.SourceKubernetesDetector); err != nil {
		t.Fatal(err)
	}
	if _, err := postgres.pool.Exec(ctx, `INSERT INTO nerv.incident_correlations (correlation_key, incident_id, active, cooldown_seconds) VALUES ($1, $2, true, 600)`, "correlation-"+incidentID, incidentID); err != nil {
		t.Fatal(err)
	}
	if _, err := postgres.pool.Exec(ctx, `INSERT INTO nerv.investigation_admission_leases (workflow_id, source, expires_at) VALUES ($1, $2, now() + interval '10 minutes')`, workflowID, investigation.SourceKubernetesDetector); err != nil {
		t.Fatal(err)
	}
	active, err := postgres.FailRunningInvestigation(ctx, incidentID, workflowID)
	if err != nil {
		t.Fatal(err)
	}
	if active != 0 {
		t.Fatalf("active leases = %d", active)
	}
	var status string
	var correlationActive bool
	var cooldown, releasedAt *time.Time
	if err := postgres.pool.QueryRow(ctx, `
SELECT i.status, c.active, c.cooldown_until, l.released_at
FROM nerv.incidents i
JOIN nerv.incident_correlations c ON c.incident_id = i.id
JOIN nerv.investigation_admission_leases l ON l.workflow_id = i.workflow_id
WHERE i.id = $1`, incidentID).Scan(&status, &correlationActive, &cooldown, &releasedAt); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || correlationActive || cooldown == nil || !cooldown.After(time.Now()) || releasedAt == nil {
		t.Fatalf("status=%q active=%v cooldown=%v released_at=%v", status, correlationActive, cooldown, releasedAt)
	}
	if _, err := postgres.FailRunningInvestigation(ctx, incidentID, workflowID); err != nil {
		t.Fatalf("idempotent cancellation error = %v", err)
	}
	if _, err := postgres.pool.Exec(ctx, `UPDATE nerv.incidents SET status = 'completed' WHERE id = $1`, incidentID); err != nil {
		t.Fatal(err)
	}
	if _, err := postgres.FailRunningInvestigation(ctx, incidentID, workflowID); !errors.Is(err, investigation.ErrInvestigationNotRunning) {
		t.Fatalf("completed cancellation error = %v", err)
	}
}

func TestReconcileTerminalInvestigationsRepairsStaleState(t *testing.T) {
	postgres := openIntegrationPostgres(t)
	ctx := context.Background()
	if _, err := postgres.pool.Exec(ctx, `CREATE SCHEMA IF NOT EXISTS dbos`); err != nil {
		t.Fatal(err)
	}
	if _, err := postgres.pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS dbos.workflow_status (workflow_uuid text PRIMARY KEY, status text)`); err != nil {
		t.Fatal(err)
	}
	incidentID := uuid.NewString()
	workflowID := "incident-" + incidentID
	if _, err := postgres.pool.Exec(ctx, `INSERT INTO nerv.incidents (id, workflow_id, source, question, status) VALUES ($1, $2, $3, 'test', 'running')`, incidentID, workflowID, investigation.SourceKubernetesDetector); err != nil {
		t.Fatal(err)
	}
	if _, err := postgres.pool.Exec(ctx, `INSERT INTO nerv.incident_correlations (correlation_key, incident_id, active, cooldown_seconds) VALUES ($1, $2, true, 600)`, "correlation-"+incidentID, incidentID); err != nil {
		t.Fatal(err)
	}
	if _, err := postgres.pool.Exec(ctx, `INSERT INTO nerv.investigation_admission_leases (workflow_id, source, expires_at) VALUES ($1, $2, now() + interval '10 minutes')`, workflowID, investigation.SourceKubernetesDetector); err != nil {
		t.Fatal(err)
	}
	if _, err := postgres.pool.Exec(ctx, `INSERT INTO dbos.workflow_status (workflow_uuid, status) VALUES ($1, 'ERROR') ON CONFLICT (workflow_uuid) DO UPDATE SET status = EXCLUDED.status`, workflowID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = postgres.pool.Exec(context.Background(), `DELETE FROM dbos.workflow_status WHERE workflow_uuid = $1`, workflowID)
	})

	reconciled, err := postgres.ReconcileTerminalInvestigations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if reconciled.IncidentsFailed != 1 || reconciled.LeasesReleased != 1 {
		t.Fatalf("reconciled = %+v", reconciled)
	}
	var status string
	var active bool
	var cooldown, releasedAt *time.Time
	if err := postgres.pool.QueryRow(ctx, `
SELECT i.status, c.active, c.cooldown_until, l.released_at
FROM nerv.incidents i
JOIN nerv.incident_correlations c ON c.incident_id = i.id
JOIN nerv.investigation_admission_leases l ON l.workflow_id = i.workflow_id
WHERE i.id = $1`, incidentID).Scan(&status, &active, &cooldown, &releasedAt); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || active || cooldown == nil || !cooldown.After(time.Now()) || releasedAt == nil {
		t.Fatalf("status=%q active=%v cooldown=%v released_at=%v", status, active, cooldown, releasedAt)
	}
}

func TestAdmissionEnforcesGlobalConcurrencyAndRate(t *testing.T) {
	postgres := openIntegrationPostgres(t)
	ctx := context.Background()
	policy := investigation.AdmissionPolicy{
		MaxConcurrent:     2,
		LeaseTTL:          time.Minute,
		AskPerMinute:      100,
		AlertPerMinute:    100,
		DetectorPerMinute: 100,
		DailyMaxTokens:    100000,
	}
	if _, err := postgres.AdmitInvestigation(ctx, "workflow-1", investigation.SourceHTTPAsk, policy); err != nil {
		t.Fatal(err)
	}
	if snapshot, err := postgres.AdmitInvestigation(ctx, "workflow-2", investigation.SourceHTTPAlert, policy); err != nil || snapshot.Active != 2 {
		t.Fatalf("second admission snapshot=%+v err=%v", snapshot, err)
	}
	_, err := postgres.AdmitInvestigation(ctx, "workflow-3", investigation.SourceKubernetesDetector, policy)
	var denied *investigation.AdmissionError
	if !errors.As(err, &denied) || denied.Reason != "concurrency_limit" {
		t.Fatalf("third admission error = %v", err)
	}
	if _, err := postgres.ReleaseInvestigation(ctx, "workflow-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := postgres.AdmitInvestigation(ctx, "workflow-3", investigation.SourceKubernetesDetector, policy); err != nil {
		t.Fatalf("admission after release: %v", err)
	}

	if _, err := postgres.pool.Exec(ctx, `TRUNCATE nerv.investigation_admission_leases, nerv.investigation_rate_windows`); err != nil {
		t.Fatal(err)
	}
	policy.MaxConcurrent = 10
	policy.AskPerMinute = 2
	for _, workflowID := range []string{"rate-1", "rate-2"} {
		if _, err := postgres.AdmitInvestigation(ctx, workflowID, investigation.SourceHTTPAsk, policy); err != nil {
			t.Fatal(err)
		}
		if _, err := postgres.ReleaseInvestigation(ctx, workflowID); err != nil {
			t.Fatal(err)
		}
	}
	_, err = postgres.AdmitInvestigation(ctx, "rate-3", investigation.SourceHTTPAsk, policy)
	if !errors.As(err, &denied) || denied.Reason != "rate_limit" {
		t.Fatalf("rate admission error = %v", err)
	}
	if _, err := postgres.AdmitInvestigation(ctx, "rate-1", investigation.SourceHTTPAsk, policy); err != nil {
		t.Fatalf("idempotent admission counted against rate: %v", err)
	}
}

func TestAdmissionSerializesConcurrentReplicas(t *testing.T) {
	postgres := openIntegrationPostgres(t)
	policy := investigation.AdmissionPolicy{MaxConcurrent: 1, LeaseTTL: time.Minute, AskPerMinute: 100, AlertPerMinute: 100, DetectorPerMinute: 100, DailyMaxTokens: 100000}
	var wg sync.WaitGroup
	var mu sync.Mutex
	accepted := 0
	denied := 0
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := postgres.AdmitInvestigation(context.Background(), "concurrent-"+string(rune('a'+i)), investigation.SourceHTTPAlert, policy)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				accepted++
				return
			}
			var admissionErr *investigation.AdmissionError
			if errors.As(err, &admissionErr) && admissionErr.Reason == "concurrency_limit" {
				denied++
				return
			}
			t.Errorf("unexpected admission error: %v", err)
		}()
	}
	wg.Wait()
	if accepted != 1 || denied != 7 {
		t.Fatalf("accepted=%d denied=%d", accepted, denied)
	}
}

func TestAdmissionEnforcesSettledDailyTokenLimit(t *testing.T) {
	postgres := openIntegrationPostgres(t)
	ctx := context.Background()
	incidentID := uuid.NewString()
	if _, err := postgres.pool.Exec(ctx, `INSERT INTO nerv.incidents (id, workflow_id, source, question, status) VALUES ($1, $2, $3, 'test', 'completed')`, incidentID, "settled-workflow", investigation.SourceHTTPAsk); err != nil {
		t.Fatal(err)
	}
	if _, err := postgres.pool.Exec(ctx, `
INSERT INTO nerv.findings (incident_id, workflow_id, answer, decision, budget, created_at)
VALUES ($1, $2, 'done', '{}'::jsonb, '{"total_tokens":120,"cost_usd":0.25}'::jsonb, now())`, incidentID, "settled-workflow"); err != nil {
		t.Fatal(err)
	}
	policy := investigation.AdmissionPolicy{MaxConcurrent: 2, LeaseTTL: time.Minute, AskPerMinute: 10, AlertPerMinute: 10, DetectorPerMinute: 10, DailyMaxTokens: 100}
	snapshot, err := postgres.AdmitInvestigation(ctx, "daily-limited", investigation.SourceHTTPAsk, policy)
	var denied *investigation.AdmissionError
	if !errors.As(err, &denied) || denied.Reason != "daily_token_limit" {
		t.Fatalf("daily admission snapshot=%+v err=%v", snapshot, err)
	}
	if snapshot.DailyTokens != 120 {
		t.Fatalf("daily tokens = %d, want 120", snapshot.DailyTokens)
	}

	policy.DailyMaxTokens = 1000
	policy.DailyMaxCostUSD = 0.20
	snapshot, err = postgres.AdmitInvestigation(ctx, "daily-cost-limited", investigation.SourceHTTPAsk, policy)
	if !errors.As(err, &denied) || denied.Reason != "daily_cost_limit" {
		t.Fatalf("daily cost admission snapshot=%+v err=%v", snapshot, err)
	}
	if snapshot.DailyCost != 0.25 {
		t.Fatalf("daily cost = %f, want 0.25", snapshot.DailyCost)
	}
}
