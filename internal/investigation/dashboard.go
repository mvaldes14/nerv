package investigation

import (
	"context"
	"fmt"
	"time"
)

type ModelUsage struct {
	Provider     string `json:"provider"`
	Model        string `json:"model"`
	Findings     int64  `json:"findings"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	TotalTokens  int64  `json:"total_tokens"`
}

type ToolUsage struct {
	Name                    string `json:"name"`
	Investigations          int64  `json:"investigations"`
	RecordedResults         int64  `json:"recorded_results"`
	EstimatedEvidenceTokens int64  `json:"estimated_evidence_tokens"`
}

type ActivityUsage struct {
	Asked               int64    `json:"asked"`
	OtherInvestigations int64    `json:"other_investigations"`
	Completed           int64    `json:"completed"`
	IncidentCompleted   int64    `json:"incident_completed"`
	Inconclusive        int64    `json:"inconclusive"`
	Failed              int64    `json:"failed"`
	Other               int64    `json:"other"`
	MeanElapsedSeconds  *float64 `json:"mean_elapsed_seconds"`
	ElapsedCount        int64    `json:"elapsed_count"`
}

type DashboardUsage struct {
	ObservedAt      time.Time     `json:"observed_at"`
	ResetAt         time.Time     `json:"reset_at"`
	WindowStart     time.Time     `json:"window_start"`
	Activity        ActivityUsage `json:"activity"`
	DailyTokens     int64         `json:"daily_tokens"`
	DailyTokenLimit int           `json:"daily_token_limit"`
	RemainingTokens *int64        `json:"remaining_tokens"`
	DailyCost       float64       `json:"daily_cost"`
	DailyCostLimit  float64       `json:"daily_cost_limit"`
	Active          int           `json:"active"`
	ActiveLimit     int           `json:"active_limit"`
	Models          []ModelUsage  `json:"models"`
	Tools           []ToolUsage   `json:"tools"`
}

// DashboardUsage reads settled usage without creating an admission lease,
// investigation or LLM request. The live admission policy owns the limits.
func (s *Service) DashboardUsage(ctx context.Context) (DashboardUsage, error) {
	reader, ok := s.store.(interface {
		ReadDashboardUsage(context.Context) (DashboardUsage, error)
	})
	if !ok {
		return DashboardUsage{}, fmt.Errorf("dashboard usage unavailable")
	}
	usage, err := reader.ReadDashboardUsage(ctx)
	if err != nil {
		return DashboardUsage{}, err
	}
	usage.DailyTokenLimit = s.admissionPolicy.DailyMaxTokens
	usage.DailyCostLimit = s.admissionPolicy.DailyMaxCostUSD
	usage.ActiveLimit = s.admissionPolicy.MaxConcurrent
	if usage.DailyTokenLimit > 0 {
		remaining := max(int64(0), int64(usage.DailyTokenLimit)-usage.DailyTokens)
		usage.RemainingTokens = &remaining
	}
	return usage, nil
}
