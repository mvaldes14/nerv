package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/mvaldes14/nerv/internal/investigation"
)

// Shared with admission so the displayed daily totals use the same accounting.
const admissionUsageSQL = `
SELECT
    count(*) FILTER (WHERE released_at IS NULL AND expires_at > $1),
    COALESCE((SELECT sum(CASE WHEN budget->>'total_tokens' ~ '^[0-9]+$' THEN (budget->>'total_tokens')::bigint ELSE 0 END)
              FROM nerv.findings WHERE created_at >= $2), 0),
    COALESCE((SELECT sum(CASE WHEN budget->>'cost_usd' ~ '^[0-9]+([.][0-9]+)?$' THEN (budget->>'cost_usd')::double precision ELSE 0 END)
              FROM nerv.findings WHERE created_at >= $2), 0)
FROM nerv.investigation_admission_leases`

func (p *Postgres) ReadDashboardUsage(ctx context.Context) (investigation.DashboardUsage, error) {
	now := time.Now().UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	usage := investigation.DashboardUsage{
		ObservedAt: now, ResetAt: day.AddDate(0, 0, 1), WindowStart: day.AddDate(0, 0, -6),
		Models: []investigation.ModelUsage{}, Tools: []investigation.ToolUsage{},
	}
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return usage, fmt.Errorf("begin dashboard read: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := tx.QueryRow(ctx, admissionUsageSQL, now, day).Scan(&usage.Active, &usage.DailyTokens, &usage.DailyCost); err != nil {
		return usage, fmt.Errorf("read dashboard admission usage: %w", err)
	}
	if err := tx.QueryRow(ctx, `
SELECT count(*) FILTER (WHERE source IN ('http.ask', 'cli')),
       count(*) FILTER (WHERE source NOT IN ('http.ask', 'cli')),
       count(*) FILTER (WHERE status = 'completed'),
       count(*) FILTER (WHERE source NOT IN ('http.ask', 'cli') AND status = 'completed'),
       count(*) FILTER (WHERE status = 'inconclusive'),
       count(*) FILTER (WHERE status = 'failed'),
       count(*) FILTER (WHERE status NOT IN ('completed', 'inconclusive', 'failed')),
       (avg(extract(epoch FROM updated_at - created_at)) FILTER (WHERE status IN ('completed', 'inconclusive', 'failed') AND updated_at >= created_at))::double precision,
       count(*) FILTER (WHERE status IN ('completed', 'inconclusive', 'failed') AND updated_at >= created_at)
FROM nerv.incidents`).Scan(&usage.Activity.Asked, &usage.Activity.OtherInvestigations, &usage.Activity.Completed,
		&usage.Activity.IncidentCompleted, &usage.Activity.Inconclusive, &usage.Activity.Failed, &usage.Activity.Other,
		&usage.Activity.MeanElapsedSeconds, &usage.Activity.ElapsedCount); err != nil {
		return usage, fmt.Errorf("read dashboard activity: %w", err)
	}
	rows, err := tx.Query(ctx, `
SELECT provider, model, count(*),
       COALESCE(sum(CASE WHEN budget->>'input_tokens' ~ '^[0-9]+$' THEN (budget->>'input_tokens')::bigint ELSE 0 END), 0),
       COALESCE(sum(CASE WHEN budget->>'output_tokens' ~ '^[0-9]+$' THEN (budget->>'output_tokens')::bigint ELSE 0 END), 0),
       COALESCE(sum(CASE WHEN budget->>'total_tokens' ~ '^[0-9]+$' THEN (budget->>'total_tokens')::bigint ELSE 0 END), 0)
FROM nerv.findings WHERE created_at >= $1
GROUP BY provider, model ORDER BY 6 DESC, provider, model`, usage.WindowStart)
	if err != nil {
		return usage, fmt.Errorf("read dashboard models: %w", err)
	}
	for rows.Next() {
		var item investigation.ModelUsage
		if err := rows.Scan(&item.Provider, &item.Model, &item.Findings, &item.InputTokens, &item.OutputTokens, &item.TotalTokens); err != nil {
			rows.Close()
			return usage, fmt.Errorf("scan dashboard model: %w", err)
		}
		usage.Models = append(usage.Models, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return usage, fmt.Errorf("read dashboard model rows: %w", err)
	}
	rows, err = tx.Query(ctx, `
WITH recent AS (
    SELECT incident_id, tools_used FROM nerv.findings WHERE created_at >= $1
), recorded AS (
    SELECT e.incident_id, substring(e.source from 6) AS name, e.summary
    FROM nerv.evidence e JOIN recent r ON r.incident_id = e.incident_id
    WHERE e.source LIKE 'tool.%' AND length(e.source) > 5
), used AS (
    SELECT incident_id, name FROM recorded
    UNION
    SELECT r.incident_id, t.value #>> '{}' AS name
    FROM recent r CROSS JOIN LATERAL jsonb_array_elements(
        CASE WHEN jsonb_typeof(r.tools_used) = 'array' THEN r.tools_used ELSE '[]'::jsonb END
    ) AS t(value)
    WHERE jsonb_typeof(t.value) = 'string' AND t.value #>> '{}' <> ''
), counts AS (
    SELECT name, count(*) AS investigations FROM used GROUP BY name
), results AS (
    SELECT name, count(*) AS recorded_results,
           COALESCE(sum(ceil(octet_length(summary) / 3.0)::bigint), 0) AS estimated_tokens
    FROM recorded GROUP BY name
)
SELECT c.name, c.investigations, COALESCE(r.recorded_results, 0), COALESCE(r.estimated_tokens, 0)
FROM counts c LEFT JOIN results r ON r.name = c.name
ORDER BY c.investigations DESC, r.recorded_results DESC NULLS LAST, c.name LIMIT 100`, usage.WindowStart)
	if err != nil {
		return usage, fmt.Errorf("read dashboard tools: %w", err)
	}
	for rows.Next() {
		var item investigation.ToolUsage
		if err := rows.Scan(&item.Name, &item.Investigations, &item.RecordedResults, &item.EstimatedEvidenceTokens); err != nil {
			rows.Close()
			return usage, fmt.Errorf("scan dashboard tool: %w", err)
		}
		usage.Tools = append(usage.Tools, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return usage, fmt.Errorf("read dashboard tool rows: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return usage, fmt.Errorf("commit dashboard read: %w", err)
	}
	return usage, nil
}
