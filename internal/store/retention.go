package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

var ErrRetentionBusy = errors.New("another retention execution holds the PostgreSQL lock")

type RetentionReport struct {
	AsOf                   time.Time        `json:"as_of"`
	InvestigationCutoff    *time.Time       `json:"investigation_cutoff"`
	LastSuccessAt          *time.Time       `json:"last_success_at"`
	EligibleInvestigations *int64           `json:"eligible_investigations"`
	Protected              map[string]int64 `json:"protected_investigations_by_reason"`
	Associated             map[string]int64 `json:"associated_records"`
	Deleted                map[string]int64 `json:"deleted_records"`
}

const retentionClockSQL = `SELECT clock_timestamp(), (SELECT last_success_at FROM nerv.retention_state WHERE singleton)`

func (p *Postgres) RetentionStatus(ctx context.Context, age time.Duration) (RetentionReport, error) {
	return retentionClock(p.pool.QueryRow(ctx, retentionClockSQL), age)
}

func retentionClock(row pgx.Row, age time.Duration) (RetentionReport, error) {
	var r RetentionReport
	if err := row.Scan(&r.AsOf, &r.LastSuccessAt); err != nil {
		return r, fmt.Errorf("read retention state: %w", err)
	}
	r.AsOf = r.AsOf.UTC()
	if r.LastSuccessAt != nil {
		last := r.LastSuccessAt.UTC()
		r.LastSuccessAt = &last
	}
	if age > 0 {
		cutoff := r.AsOf.Add(-age)
		r.InvestigationCutoff = &cutoff
	}
	return r, nil
}

// DBOS v1.8.0 will not resume SUCCESS or ERROR, including on a duplicate
// RunWorkflow call. All other states (including CANCELLED, exhausted recovery
// and missing rows) fail closed. This is a read-only check of the same system
// table used by terminal reconciliation. Never mutate DBOS state here.
//
// A shared batch's leader is kept until no other incident's item remains.
// A terminal batch is never reopened by the notification writer.
const retentionReasonSQL = `CASE
    WHEN i.status NOT IN ('completed', 'inconclusive', 'failed') THEN 'non_terminal'
    WHEN NOT EXISTS (SELECT 1 FROM dbos.workflow_status w
        WHERE w.workflow_uuid = i.workflow_id AND w.status IN ('SUCCESS', 'ERROR')) THEN 'workflow_not_settled'
    WHEN EXISTS (SELECT 1 FROM nerv.remediation_proposals p WHERE p.incident_id = i.id) THEN 'remediation_proposal'
    WHEN EXISTS (SELECT 1 FROM nerv.investigation_admission_leases l
        WHERE l.workflow_id = i.workflow_id AND l.released_at IS NULL) THEN 'unreleased_admission_lease'
    WHEN EXISTS (SELECT 1 FROM nerv.incident_correlations c
        WHERE c.incident_id = i.id AND (c.active OR c.cooldown_until > now())) THEN 'active_correlation_or_cooldown'
    WHEN EXISTS (SELECT 1 FROM nerv.notification_attempts n
        WHERE n.incident_id = i.id AND n.status NOT IN ('sent', 'failed'))
      OR EXISTS (SELECT 1 FROM nerv.notification_batches b
        WHERE b.leader_incident_id = i.id AND b.state NOT IN ('sent', 'failed'))
      OR EXISTS (SELECT 1 FROM nerv.notification_batch_items bi
        JOIN nerv.notification_batches b ON b.id = bi.batch_id
        WHERE bi.incident_id = i.id AND b.state NOT IN ('sent', 'failed')) THEN 'pending_notification'
    WHEN EXISTS (SELECT 1 FROM nerv.notification_batches b
        JOIN nerv.notification_batch_items bi ON bi.batch_id = b.id
        WHERE b.leader_incident_id = i.id AND bi.incident_id <> i.id) THEN 'shared_notification_batch'
    WHEN EXISTS (SELECT 1 FROM nerv.findings f WHERE f.incident_id = i.id
        AND f.created_at >= date_trunc('day', now(), 'UTC')) THEN 'current_admission_window'
    ELSE '' END`

const retentionCountsSQL = `
SELECT
  (SELECT count(*) FROM nerv.findings f JOIN picked p ON p.id = f.incident_id),
  (SELECT count(*) FROM nerv.evidence e JOIN picked p ON p.id = e.incident_id),
  (SELECT count(*) FROM nerv.investigation_notes n JOIN picked p ON p.id = n.incident_id),
  (SELECT count(*) FROM nerv.notification_attempts n JOIN picked p ON p.id = n.incident_id),
  (SELECT count(*) FROM nerv.notification_batches b JOIN picked p ON p.id = b.leader_incident_id),
  (SELECT count(*) FROM nerv.notification_batch_items bi JOIN picked p ON p.id = bi.incident_id),
  (SELECT count(*) FROM nerv.incident_correlations c JOIN picked p ON p.id = c.incident_id),
  (SELECT count(*) FROM nerv.investigation_admission_leases l JOIN picked p ON p.workflow_id = l.workflow_id)`

func readRetentionCounts(row pgx.Row) (map[string]int64, error) {
	var findings, evidence, notes, attempts, batches, items, correlations, leases int64
	if err := row.Scan(&findings, &evidence, &notes, &attempts, &batches, &items, &correlations, &leases); err != nil {
		return nil, fmt.Errorf("count retention associations: %w", err)
	}
	return map[string]int64{
		"findings": findings, "evidence": evidence, "investigation_notes": notes, "notification_attempts": attempts,
		"notification_batches": batches, "notification_batch_items": items,
		"incident_correlations": correlations, "admission_leases": leases,
	}, nil
}

// RunRetention takes one session-level lock for the whole pass, including the
// gaps between committed batches. Cancellation discards the connection if its
// lock state cannot be confirmed. The dry run only uses a read-only snapshot.
func (p *Postgres) RunRetention(ctx context.Context, age time.Duration, batchSize int, dryRun bool) (RetentionReport, error) {
	if age < 0 || batchSize < 1 || batchSize > 1000 {
		return RetentionReport{}, errors.New("invalid retention age or batch size")
	}
	if age == 0 {
		return p.RetentionStatus(ctx, age)
	}
	conn, err := p.pool.Acquire(ctx)
	if err != nil {
		return RetentionReport{}, fmt.Errorf("acquire retention connection: %w", err)
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(170110, 1)`).Scan(&locked); err != nil {
		closeRetentionConnection(conn.Hijack())
		return RetentionReport{}, fmt.Errorf("acquire retention lock: %w", err)
	}
	if !locked {
		return RetentionReport{}, ErrRetentionBusy
	}
	// Registered before any work: unlock before returning the session to the
	// pool, including on early errors. Discard it if unlock cannot be confirmed.
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var unlocked bool
		if err := conn.QueryRow(unlockCtx, `SELECT pg_advisory_unlock(170110, 1)`).Scan(&unlocked); err != nil || !unlocked {
			closeRetentionConnection(conn.Hijack())
		}
	}()
	if dryRun {
		return previewRetention(ctx, conn.Conn(), age)
	}
	r, err := retentionClock(conn.QueryRow(ctx, retentionClockSQL), age)
	if err != nil {
		return r, err
	}

	r.EligibleInvestigations = new(int64)
	r.Protected = make(map[string]int64)
	r.Associated = make(map[string]int64)
	r.Deleted = make(map[string]int64)
	var cursor retentionCursor
	for {
		var more bool
		cursor, more, err = runRetentionBatch(ctx, conn.Conn(), &r, cursor, batchSize)
		if err != nil {
			return r, fmt.Errorf("retention batch: %w", err)
		}
		if !more {
			break
		}
	}
	var last time.Time
	if err := conn.QueryRow(ctx, `INSERT INTO nerv.retention_state (singleton, last_success_at)
VALUES (true, clock_timestamp()) ON CONFLICT (singleton) DO UPDATE SET last_success_at = EXCLUDED.last_success_at
RETURNING last_success_at`).Scan(&last); err != nil {
		return r, fmt.Errorf("record retention success: %w", err)
	}
	last = last.UTC()
	r.LastSuccessAt = &last
	return r, nil
}

func closeRetentionConnection(conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = conn.Close(ctx)
	// pgx can close asynchronously after query cancellation. Give the backend
	// a bounded chance to release its session lock before returning.
	select {
	case <-conn.PgConn().CleanupDone():
	case <-ctx.Done():
	}
}

func previewRetention(ctx context.Context, conn *pgx.Conn, age time.Duration) (RetentionReport, error) {
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return RetentionReport{}, fmt.Errorf("begin retention preview: %w", err)
	}
	defer rollbackRetention(tx)
	r, err := retentionClock(tx.QueryRow(ctx, retentionClockSQL), age)
	if err != nil {
		return r, err
	}
	rows, err := tx.Query(ctx, `SELECT `+retentionReasonSQL+` AS reason, count(*)
FROM nerv.incidents i WHERE i.updated_at <= $1 GROUP BY reason`, r.InvestigationCutoff)
	if err != nil {
		return r, fmt.Errorf("preview retention eligibility: %w", err)
	}
	var reason string
	var count, eligible int64
	protected := make(map[string]int64)
	if _, err := pgx.ForEachRow(rows, []any{&reason, &count}, func() error {
		if reason == "" {
			eligible = count
		} else {
			protected[reason] = count
		}
		return nil
	}); err != nil {
		return r, fmt.Errorf("read retention eligibility: %w", err)
	}
	r.EligibleInvestigations = &eligible
	r.Protected = protected
	r.Deleted = make(map[string]int64)
	r.Associated, err = readRetentionCounts(tx.QueryRow(ctx, `WITH picked AS MATERIALIZED (
SELECT i.id, i.workflow_id FROM nerv.incidents i WHERE i.updated_at <= $1 AND (`+retentionReasonSQL+`) = ''
)`+retentionCountsSQL, r.InvestigationCutoff))
	return r, err
}

func rollbackRetention(tx pgx.Tx) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = tx.Rollback(ctx)
}

type retentionCursor struct {
	updated time.Time
	id      string
}

func runRetentionBatch(ctx context.Context, conn *pgx.Conn, r *RetentionReport, cursor retentionCursor, limit int) (retentionCursor, bool, error) {
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return cursor, false, err
	}
	defer rollbackRetention(tx)
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '2s'; SET LOCAL statement_timeout = '30s'`); err != nil {
		return cursor, false, err
	}
	rows, err := tx.Query(ctx, `WITH page AS MATERIALIZED (
    SELECT id, workflow_id, status, updated_at FROM nerv.incidents
    WHERE (updated_at, id) > ($1, $2) AND updated_at <= $3
    ORDER BY updated_at, id LIMIT $4
)
SELECT i.id, i.updated_at, `+retentionReasonSQL+` FROM page i ORDER BY i.updated_at, i.id`, cursor.updated, cursor.id, r.InvestigationCutoff, limit)
	if err != nil {
		return cursor, false, err
	}
	var id, reason string
	var updated time.Time
	var candidates []string
	tag, err := pgx.ForEachRow(rows, []any{&id, &updated, &reason}, func() error {
		cursor = retentionCursor{updated, id}
		if reason == "" {
			candidates = append(candidates, id)
		} else {
			r.Protected[reason]++
		}
		return nil
	})
	if err != nil || len(candidates) == 0 {
		return cursor, tag.RowsAffected() == int64(limit), err
	}
	// Admission leases lack an incident FK. Take the same lock as their
	// writers, before locking parents (also the order used by cancellation).
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('nerv-investigation-admission'))`); err != nil {
		return cursor, false, err
	}
	// FOR UPDATE conflicts with FK checks. Lock incident parents first, then
	// their led batches: a new batch item for a different incident references
	// the batch, not the leader. Re-read eligibility in a fresh statement so
	// any FK inserts that committed while we waited are visible.
	if _, err := tx.Exec(ctx, `SELECT id FROM nerv.incidents WHERE id = ANY($1) ORDER BY id FOR UPDATE`, candidates); err != nil {
		return cursor, false, err
	}
	if _, err := tx.Exec(ctx, `SELECT id FROM nerv.notification_batches WHERE leader_incident_id = ANY($1) ORDER BY id FOR UPDATE`, candidates); err != nil {
		return cursor, false, err
	}
	picked, counts, err := deleteRetentionCandidates(ctx, tx, candidates, *r.InvestigationCutoff, r.Protected)
	if err != nil {
		return cursor, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return cursor, false, err
	}
	*r.EligibleInvestigations += picked
	r.Deleted["investigations"] += picked
	for category, count := range counts {
		r.Associated[category] += count
		r.Deleted[category] += count
	}
	return cursor, tag.RowsAffected() == int64(limit), nil
}

func deleteRetentionCandidates(ctx context.Context, tx pgx.Tx, candidates []string, cutoff time.Time, protected map[string]int64) (int64, map[string]int64, error) {
	rows, err := tx.Query(ctx, `SELECT i.id, CASE WHEN i.updated_at > $2 THEN 'changed_during_run' ELSE `+retentionReasonSQL+` END
FROM nerv.incidents i WHERE i.id = ANY($1)`, candidates, cutoff)
	if err != nil {
		return 0, nil, err
	}
	var id, reason string
	var ids []string
	if _, err := pgx.ForEachRow(rows, []any{&id, &reason}, func() error {
		if reason == "" {
			ids = append(ids, id)
		} else {
			protected[reason]++
		}
		return nil
	}); err != nil || len(ids) == 0 {
		return 0, nil, err
	}
	counts, err := readRetentionCounts(tx.QueryRow(ctx, `WITH picked AS MATERIALIZED (
SELECT id, workflow_id FROM nerv.incidents WHERE id = ANY($1)
)`+retentionCountsSQL, ids))
	if err != nil {
		return 0, nil, err
	}
	// The non-FK rows are deleted explicitly. Recheck correlation state in the DELETE
	// because a correlation key can be reassigned to a new incident.
	result, err := tx.Exec(ctx, `DELETE FROM nerv.incident_correlations
WHERE incident_id = ANY($1) AND NOT active AND (cooldown_until IS NULL OR cooldown_until <= now())`, ids)
	if err != nil {
		return 0, nil, fmt.Errorf("delete expired correlations: %w", err)
	}
	counts["incident_correlations"] = result.RowsAffected()
	result, err = tx.Exec(ctx, `DELETE FROM nerv.investigation_admission_leases l USING nerv.incidents i
WHERE i.id = ANY($1) AND l.workflow_id = i.workflow_id AND l.released_at IS NOT NULL`, ids)
	if err != nil {
		return 0, nil, fmt.Errorf("delete released admission leases: %w", err)
	}
	counts["admission_leases"] = result.RowsAffected()
	// Operators can delete notes concurrently. Count actual deletes rather
	// than attributing a concurrent operator deletion to retention.
	result, err = tx.Exec(ctx, `DELETE FROM nerv.investigation_notes WHERE incident_id = ANY($1)`, ids)
	if err != nil {
		return 0, nil, fmt.Errorf("delete expired investigation notes: %w", err)
	}
	counts["investigation_notes"] = result.RowsAffected()
	result, err = tx.Exec(ctx, `DELETE FROM nerv.incidents WHERE id = ANY($1)`, ids)
	if err != nil {
		return 0, nil, fmt.Errorf("delete expired investigations: %w", err)
	}
	if result.RowsAffected() != int64(len(ids)) {
		return 0, nil, errors.New("retention deletion did not affect all selected investigations")
	}
	return result.RowsAffected(), counts, nil
}
