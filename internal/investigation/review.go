package investigation

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/mvaldes14/nerv/internal/telemetry"
)

// CompleteReview makes one tool-free model call under shared ask admission.
// Reviews have no finding, so their usage is returned to the caller but is not
// included in the store's settled daily totals.
func (s *Service) CompleteReview(ctx context.Context, messages []AgentMessage) (response AgentResponse, err error) {
	request := AgentRequest{
		Messages:        messages,
		ResponseFormat:  map[string]any{"type": "json_object"},
		MaxOutputTokens: 1024,
	}
	remaining := s.agentBudget.MaxTokens - estimateRequestTokens(request)
	if remaining <= 0 {
		return AgentResponse{}, errors.New("review input exceeds token budget")
	}
	request.MaxOutputTokens = min(request.MaxOutputTokens, remaining)

	policy := s.admissionPolicy
	leaseID := "review-" + uuid.NewString()
	snapshot, err := s.store.AdmitInvestigation(ctx, leaseID, SourceHTTPAsk, policy)
	if err != nil {
		var denied *AdmissionError
		if errors.As(err, &denied) {
			telemetry.RecordAdmission(ctx, SourceHTTPAsk, "denied", denied.Reason, snapshot.Active, policy.MaxConcurrent, snapshot.DailyTokens, policy.DailyMaxTokens, snapshot.DailyCost, policy.DailyMaxCostUSD)
		}
		return AgentResponse{}, fmt.Errorf("admit review: %w", err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		active, releaseErr := s.store.ReleaseInvestigation(cleanup, leaseID)
		if releaseErr != nil {
			err = errors.Join(err, fmt.Errorf("release review admission: %w", releaseErr))
			return
		}
		telemetry.RecordAdmissionActive(cleanup, active, policy.MaxConcurrent)
	}()
	telemetry.RecordAdmission(ctx, SourceHTTPAsk, "accepted", "", snapshot.Active, policy.MaxConcurrent, snapshot.DailyTokens, policy.DailyMaxTokens, snapshot.DailyCost, policy.DailyMaxCostUSD)

	modelCtx, cancel := context.WithTimeout(ctx, min(s.agentBudget.ModelTimeout, s.agentBudget.Timeout))
	defer cancel()
	return s.agent.Complete(modelCtx, request)
}
