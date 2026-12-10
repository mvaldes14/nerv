package store

import (
	"context"
	"testing"
	"time"

	"github.com/mvaldes14/nerv/internal/investigation"
)

func TestDashboardUsageMatchesAdmissionAndAggregatesHistory(t *testing.T) {
	p := openIntegrationPostgres(t)
	ctx := context.Background()
	now := time.Now().UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	for _, id := range []string{"stats-today", "stats-yesterday", "stats-old"} {
		createCompletedIncident(t, p, id)
	}
	_, err := p.pool.Exec(ctx, `
UPDATE nerv.findings SET budget = '{"total_tokens":120,"input_tokens":100,"output_tokens":20}'::jsonb,
    provider = 'gateway', model = 'model-a', created_at = $1,
    tools_used = '["get_cluster_health",null,42,"",{},"get_cluster_health"]'::jsonb WHERE incident_id = 'stats-today'`, day)
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.pool.Exec(ctx, `
UPDATE nerv.findings SET budget = '{"total_tokens":200}'::jsonb, provider = 'gateway', model = 'model-a',
    created_at = $1 WHERE incident_id = 'stats-yesterday'`, day.AddDate(0, 0, -1))
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.pool.Exec(ctx, `
UPDATE nerv.findings SET budget = '{"total_tokens":500}'::jsonb, created_at = $1 WHERE incident_id = 'stats-old'`, day.AddDate(0, 0, -8))
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.pool.Exec(ctx, `UPDATE nerv.incidents SET source = CASE id WHEN 'stats-yesterday' THEN 'kubernetes.detector' ELSE 'cli' END WHERE id IN ('stats-yesterday', 'stats-old')`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.pool.Exec(ctx, `INSERT INTO nerv.investigation_admission_leases (workflow_id, source, expires_at)
VALUES ('stats-lease', 'http.ask', $1)`, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	usage, err := p.ReadDashboardUsage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if usage.DailyTokens != 120 || usage.Active != 1 || !usage.ResetAt.Equal(day.AddDate(0, 0, 1)) {
		t.Fatalf("unexpected daily usage: %+v", usage)
	}
	snapshot, err := p.AdmitInvestigation(ctx, "stats-denied", investigation.SourceHTTPAsk, investigation.AdmissionPolicy{DailyMaxTokens: 120})
	if err == nil || snapshot.DailyTokens != usage.DailyTokens || snapshot.Active != usage.Active {
		t.Fatalf("admission disagrees: %+v, %v", snapshot, err)
	}
	if usage.Activity.Asked != 2 || usage.Activity.IncidentCompleted != 1 || usage.Activity.Completed != 3 {
		t.Fatalf("unexpected activity: %+v", usage.Activity)
	}
	if len(usage.Models) != 1 || usage.Models[0].TotalTokens != 320 || usage.Models[0].Findings != 2 {
		t.Fatalf("unexpected model usage: %+v", usage.Models)
	}
	tools := make(map[string]investigation.ToolUsage)
	for _, tool := range usage.Tools {
		tools[tool.Name] = tool
	}
	if len(tools) != 3 || tools["describe_resource"].RecordedResults != 2 || tools["describe_resource"].Investigations != 2 ||
		tools["get_cluster_health"].Investigations != 2 || tools["get_cluster_health"].RecordedResults != 0 {
		t.Fatalf("unexpected tool usage: %+v", usage.Tools)
	}
	var leases int
	if err := p.pool.QueryRow(ctx, `SELECT count(*) FROM nerv.investigation_admission_leases`).Scan(&leases); err != nil || leases != 1 {
		t.Fatalf("stats changed admission leases: %d %v", leases, err)
	}
}
