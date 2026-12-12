package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

const testRetentionAge = 24 * time.Hour

func retentionExec(t *testing.T, p *Postgres, sql string, args ...any) {
	t.Helper()
	if _, err := p.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func retentionDB(t *testing.T) *Postgres {
	t.Helper()
	p := openIntegrationPostgres(t)
	retentionExec(t, p, `CREATE SCHEMA IF NOT EXISTS dbos;
CREATE TABLE IF NOT EXISTS dbos.workflow_status (workflow_uuid text PRIMARY KEY, status text);
TRUNCATE nerv.retention_state`)
	return p
}

func retentionIncident(t *testing.T, p *Postgres, key, status string, days int) string {
	t.Helper()
	id := t.Name() + "/" + key
	createCompletedIncident(t, p, id)
	retentionExec(t, p, `UPDATE nerv.incidents SET created_at = now() - interval '200 days', updated_at = now() - $2 * interval '1 day' WHERE id = $1`, id, days)
	retentionExec(t, p, `UPDATE nerv.findings SET created_at = now() - interval '100 days' WHERE incident_id = $1`, id)
	if status != "" {
		retentionExec(t, p, `INSERT INTO dbos.workflow_status (workflow_uuid, status) VALUES ($1, $2)`, "workflow-"+id, status)
		t.Cleanup(func() {
			retentionExec(t, p, `DELETE FROM dbos.workflow_status WHERE workflow_uuid = $1`, "workflow-"+id)
		})
	}
	return id
}

func retentionCount(t *testing.T, p *Postgres, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := p.pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRetentionEligibilityAndDryRun(t *testing.T) {
	p := retentionDB(t)
	ctx := context.Background()
	old := retentionIncident(t, p, "old", "SUCCESS", 90)
	failed := retentionIncident(t, p, "failed", "ERROR", 90)
	retentionExec(t, p, `UPDATE nerv.incidents SET status = 'failed' WHERE id = $1`, failed)
	recent := retentionIncident(t, p, "recent-terminal", "SUCCESS", 0)
	for _, id := range []string{old, recent} {
		if _, err := p.CreateNote(ctx, id, "Recent operator note"); err != nil {
			t.Fatal(err)
		}
	}
	running := retentionIncident(t, p, "running", "PENDING", 90)
	retentionExec(t, p, `UPDATE nerv.incidents SET status = 'running' WHERE id = $1`, running)
	for _, status := range []string{"PENDING", "ENQUEUED", "CANCELLED", "MAX_RECOVERY_ATTEMPTS_EXCEEDED", ""} {
		_ = retentionIncident(t, p, "workflow-"+status, status, 90)
	}
	proposal := retentionIncident(t, p, "proposed", "SUCCESS", 90)
	if _, err := remediationServiceForTest(t, p).Create(ctx, proposal, remediationRequestForTest()); err != nil {
		t.Fatal(err)
	}
	// Resolved proposals must protect audit history too.
	retentionExec(t, p, `UPDATE nerv.remediation_proposals SET status = 'expired' WHERE incident_id = $1`, proposal)
	leased := retentionIncident(t, p, "leased", "SUCCESS", 90)
	retentionExec(t, p, `INSERT INTO nerv.investigation_admission_leases (workflow_id, source, expires_at, released_at)
VALUES ($1, 'ask', now() + interval '1 hour', NULL), ($2, 'ask', now() - interval '1 day', now() - interval '1 day')`, "workflow-"+leased, "workflow-"+old)
	active := retentionIncident(t, p, "active-correlation", "SUCCESS", 90)
	cooldown := retentionIncident(t, p, "cooldown", "SUCCESS", 90)
	retentionExec(t, p, `INSERT INTO nerv.incident_correlations (correlation_key, incident_id, active, cooldown_until)
VALUES ('expired', $1, false, now() - interval '1 day'), ('cooldown', $2, false, now() + interval '1 hour'), ('active', $3, true, NULL)`, old, cooldown, active)
	pending := retentionIncident(t, p, "pending-attempt", "SUCCESS", 90)
	retentionExec(t, p, `UPDATE nerv.incidents SET status = 'inconclusive' WHERE id = $1`, old)
	if err := p.RecordNotification(ctx, pending, "gotify", "", "pending", ""); err != nil {
		t.Fatal(err)
	}
	if err := p.RecordNotification(ctx, old, "gotify", "external", "sent", ""); err != nil {
		t.Fatal(err)
	}
	daily := retentionIncident(t, p, "current-budget", "SUCCESS", 90)
	retentionExec(t, p, `UPDATE nerv.findings SET created_at = now() WHERE incident_id = $1`, daily)

	n := retentionCount(t, p, `SELECT count(*) FROM nerv.incidents`)
	preview, err := p.RunRetention(ctx, testRetentionAge, 1, true)
	if err != nil || preview.EligibleInvestigations == nil || *preview.EligibleInvestigations != 2 || preview.LastSuccessAt != nil || preview.InvestigationCutoff == nil || len(preview.Deleted) != 0 {
		t.Fatalf("preview %+v, err=%v", preview, err)
	}
	wantProtected := map[string]int64{"non_terminal": 1, "workflow_not_settled": 5, "remediation_proposal": 1,
		"unreleased_admission_lease": 1, "active_correlation_or_cooldown": 2, "pending_notification": 1, "current_admission_window": 1}
	wantAssociated := map[string]int64{"findings": 2, "evidence": 4, "investigation_notes": 1, "notification_attempts": 1, "notification_batches": 0,
		"notification_batch_items": 0, "incident_correlations": 1, "admission_leases": 1}
	if !reflect.DeepEqual(preview.Protected, wantProtected) || !reflect.DeepEqual(preview.Associated, wantAssociated) {
		t.Fatalf("unexpected preview: %+v", preview)
	}
	if got := retentionCount(t, p, `SELECT count(*) FROM nerv.incidents`); got != n {
		t.Fatalf("dry run changed investigation count: %d -> %d", n, got)
	}
	if got := retentionCount(t, p, `SELECT count(*) FROM nerv.investigation_notes WHERE incident_id = $1`, old); got != 1 {
		t.Fatalf("dry run left %d notes, want 1", got)
	}
	// Administrative connections must be able to preview without any writes,
	// even against a database in default read-only mode.
	readOnly, err := Connect(ctx, os.Getenv("NERV_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer readOnly.Close()
	conn, err := readOnly.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SET default_transaction_read_only = on`); err != nil {
		t.Fatal(err)
	}
	if _, err := previewRetention(ctx, conn.Conn(), testRetentionAge); err != nil {
		t.Fatal(err)
	}
	run, err := p.RunRetention(ctx, testRetentionAge, 2, false)
	if err != nil || run.LastSuccessAt == nil || run.EligibleInvestigations == nil || *run.EligibleInvestigations != 2 || !reflect.DeepEqual(run.Associated, wantAssociated) || run.Deleted["investigation_notes"] != 1 {
		t.Fatalf("run %+v, err=%v", run, err)
	}
	for _, query := range []string{
		`SELECT count(*) FROM nerv.incidents WHERE id = $1`, `SELECT count(*) FROM nerv.evidence WHERE incident_id = $1`,
		`SELECT count(*) FROM nerv.findings WHERE incident_id = $1`, `SELECT count(*) FROM nerv.notification_attempts WHERE incident_id = $1`,
		`SELECT count(*) FROM nerv.incident_correlations WHERE incident_id = $1`,
		`SELECT count(*) FROM nerv.investigation_notes WHERE incident_id = $1`,
		`SELECT count(*) FROM nerv.investigation_admission_leases WHERE workflow_id = 'workflow-' || $1`,
	} {
		if got := retentionCount(t, p, query, old); got != 0 {
			t.Fatalf("left %d rows: %s", got, query)
		}
	}
	if got := retentionCount(t, p, `SELECT count(*) FROM nerv.investigation_notes WHERE incident_id = $1`, recent); got != 1 {
		t.Fatalf("retention left %d notes on a recent investigation, want 1", got)
	}
	if got := retentionCount(t, p, `SELECT count(*) FROM dbos.workflow_status WHERE workflow_uuid = 'workflow-' || $1`, old); got != 1 {
		t.Fatal("DBOS workflow state was removed")
	}
	if got := retentionCount(t, p, `SELECT count(*) FROM nerv.incidents`); got != n-2 {
		t.Fatalf("unexpected retained count %d of %d", got, n)
	}
	status, err := p.RetentionStatus(ctx, testRetentionAge)
	if err != nil || status.LastSuccessAt == nil || !status.LastSuccessAt.Equal(*run.LastSuccessAt) {
		t.Fatalf("status %+v, err=%v", status, err)
	}
	assertRetentionEligibilityJSON(t, status, "null")
	preview, err = p.RunRetention(ctx, testRetentionAge, 1, true)
	if err != nil {
		t.Fatal(err)
	}
	assertRetentionEligibilityJSON(t, preview, "0")
}

func assertRetentionEligibilityJSON(t *testing.T, r RetentionReport, want string) {
	t.Helper()
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if got := string(fields["eligible_investigations"]); got != want {
		t.Fatalf("eligible_investigations = %q, want %q", got, want)
	}
}

func TestRetentionSharedAndPendingNotificationBatches(t *testing.T) {
	p := retentionDB(t)
	ctx := context.Background()
	leader := retentionIncident(t, p, "old-leader", "SUCCESS", 100)
	follower := retentionIncident(t, p, "recent-item", "SUCCESS", 0)
	expired := retentionIncident(t, p, "old-item", "SUCCESS", 90)
	pendingLeader := retentionIncident(t, p, "pending-leader", "SUCCESS", 90)
	pendingFollower := retentionIncident(t, p, "pending-item", "SUCCESS", 90)
	retentionExec(t, p, `INSERT INTO nerv.notification_batches (id, sink, leader_incident_id, state, due_at) VALUES
('shared', 'gotify', $1, 'sent', now()), ('pending', 'gotify', $2, 'pending', now())`, leader, pendingLeader)
	retentionExec(t, p, `INSERT INTO nerv.notification_batch_items (batch_id, incident_id) VALUES
('shared', $1), ('shared', $2), ('shared', $3), ('pending', $4), ('pending', $5)`, leader, follower, expired, pendingLeader, pendingFollower)
	if err := p.RecordNotification(ctx, follower, "gotify", "existing", "sent", ""); err != nil {
		t.Fatal(err)
	}
	run, err := p.RunRetention(ctx, testRetentionAge, 1, false)
	if err != nil || run.Deleted["investigations"] != 1 || run.Deleted["notification_batch_items"] != 1 || run.Deleted["notification_batches"] != 0 ||
		run.Protected["shared_notification_batch"] != 1 || run.Protected["pending_notification"] != 2 {
		t.Fatalf("run %+v, err=%v", run, err)
	}
	if got := retentionCount(t, p, `SELECT count(*) FROM nerv.notification_batch_items WHERE batch_id = 'shared' AND incident_id = $1`, follower); got != 1 {
		t.Fatal("retained investigation lost batch state")
	}
	if external, sent, err := p.SentNotification(ctx, follower, "gotify"); err != nil || !sent || external != "existing" {
		t.Fatalf("retained notification: %q, %v, %v", external, sent, err)
	}
	retentionExec(t, p, `UPDATE nerv.incidents SET updated_at = now() - interval '90 days' WHERE id = $1`, follower)
	for range 2 {
		if _, err := p.RunRetention(ctx, testRetentionAge, 1, false); err != nil {
			t.Fatal(err)
		}
	}
	if got := retentionCount(t, p, `SELECT count(*) FROM nerv.notification_batches WHERE id = 'shared'`); got != 0 {
		t.Fatal("terminal batch remained after all its investigations expired")
	}
	if got := retentionCount(t, p, `SELECT count(*) FROM nerv.notification_batch_items WHERE batch_id = 'pending'`); got != 2 {
		t.Fatal("pending batch lost its items")
	}
}

func TestRetentionPartialFailureRollsBackBatch(t *testing.T) {
	p := retentionDB(t)
	ctx := context.Background()
	_ = retentionIncident(t, p, "first", "SUCCESS", 100)
	second := retentionIncident(t, p, "second", "SUCCESS", 90)
	retentionExec(t, p, `INSERT INTO nerv.incident_correlations (correlation_key, incident_id, active) VALUES ('second', $1, false)`, second)
	retentionExec(t, p, `INSERT INTO nerv.investigation_admission_leases (workflow_id, source, expires_at, released_at) VALUES ($1, 'ask', now(), now())`, "workflow-"+second)
	retentionExec(t, p, `CREATE FUNCTION nerv.retention_test_fail() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
IF OLD.id LIKE '%/second' THEN RAISE EXCEPTION 'injected retention failure'; END IF;
RETURN OLD; END $$;
CREATE TRIGGER retention_test_fail BEFORE DELETE ON nerv.incidents FOR EACH ROW EXECUTE FUNCTION nerv.retention_test_fail()`)
	cleanup := func() {
		retentionExec(t, p, `DROP TRIGGER IF EXISTS retention_test_fail ON nerv.incidents; DROP FUNCTION IF EXISTS nerv.retention_test_fail()`)
	}
	t.Cleanup(cleanup)
	run, err := p.RunRetention(ctx, testRetentionAge, 1, false)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || run.Deleted["investigations"] != 1 || run.LastSuccessAt != nil {
		t.Fatalf("run %+v, err=%v", run, err)
	}
	if got := retentionCount(t, p, `SELECT count(*) FROM nerv.incident_correlations c
JOIN nerv.incidents i ON i.id = c.incident_id JOIN nerv.investigation_admission_leases l ON l.workflow_id = i.workflow_id`); got != 1 {
		t.Fatal("failed batch changed relationships")
	}
	cleanup()
	retry, err := p.RunRetention(ctx, testRetentionAge, 1, false)
	if err != nil || retry.Deleted["investigations"] != 1 || retry.LastSuccessAt == nil {
		t.Fatalf("retry %+v, err=%v", retry, err)
	}
}

func TestRetentionRechecksProtectionAfterWaitingForLock(t *testing.T) {
	p := retentionDB(t)
	id := retentionIncident(t, p, "proposed-during-retention", "SUCCESS", 90)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	block, err := p.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer block.Rollback(context.Background())
	if _, err := block.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('nerv-investigation-admission'))`); err != nil {
		t.Fatal(err)
	}
	var blocker int32
	if err := block.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blocker); err != nil {
		t.Fatal(err)
	}
	type result struct {
		r   RetentionReport
		err error
	}
	done := make(chan result, 1)
	go func() { r, err := p.RunRetention(ctx, testRetentionAge, 1, false); done <- result{r, err} }()
	waitForRetentionLock(t, p, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
AND $1 = ANY(pg_blocking_pids(pid))`, blocker)
	// The initial scan already selected the incident. The locked recheck must
	// observe the new proposal before any cascade can remove it.
	if _, err := remediationServiceForTest(t, p).Create(ctx, id, remediationRequestForTest()); err != nil {
		t.Fatal(err)
	}
	if err := block.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		if result.err != nil || result.r.Protected["remediation_proposal"] != 1 || result.r.Deleted["investigations"] != 0 {
			t.Fatalf("run %+v, err=%v", result.r, result.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("retention did not finish")
	}
	if got := retentionCount(t, p, `SELECT count(*) FROM nerv.remediation_proposals WHERE incident_id = $1`, id); got != 1 {
		t.Fatal("concurrent proposal was not retained")
	}
}

func waitForRetentionLock(t *testing.T, p *Postgres, query string, args ...any) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for retentionCount(t, p, query, args...) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("retention did not reach expected lock state")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRetentionReleasesConnectionAndLockWhenStateReadFails(t *testing.T) {
	p := retentionDB(t)
	ctx := context.Background()
	retentionExec(t, p, `ALTER TABLE nerv.retention_state RENAME TO retention_state_unavailable`)
	t.Cleanup(func() {
		retentionExec(t, p, `ALTER TABLE IF EXISTS nerv.retention_state_unavailable RENAME TO retention_state`)
	})

	_, err := p.RunRetention(ctx, testRetentionAge, 1, false)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42P01" {
		t.Fatalf("expected undefined-table error reading retention state, got %v", err)
	}
	if got := p.pool.Stat().AcquiredConns(); got != 0 {
		t.Fatalf("retention left %d acquired connections", got)
	}
	if got := retentionCount(t, p, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND classid = 170110 AND objid = 1
AND granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`); got != 0 {
		t.Fatal("failed run left the retention advisory lock held")
	}
}

func TestRetentionConcurrentExecutionAndCancellation(t *testing.T) {
	p := retentionDB(t)
	_ = retentionIncident(t, p, "old", "SUCCESS", 90)
	ctx := context.Background()
	// Stall the first run before it can delete, while it holds the execution lock.
	block, err := p.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer block.Rollback(ctx)
	if _, err := block.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('nerv-investigation-admission'))`); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := p.RunRetention(runCtx, testRetentionAge, 1, false); done <- err }()
	waitForRetentionLock(t, p, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND classid = 170110 AND objid = 1 AND granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`)
	other, err := Connect(ctx, os.Getenv("NERV_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.RunRetention(ctx, testRetentionAge, 1, false); !errors.Is(err, ErrRetentionBusy) {
		t.Fatalf("second execution returned %v", err)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled run returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("retention did not stop on cancellation")
	}
	if err := block.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	retry, err := other.RunRetention(ctx, testRetentionAge, 1, false)
	if err != nil || retry.Deleted["investigations"] != 1 {
		t.Fatalf("retry %+v, err=%v", retry, err)
	}
}
