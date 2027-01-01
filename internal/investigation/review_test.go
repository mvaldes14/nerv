package investigation

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

type reviewModel func(context.Context, AgentRequest) (AgentResponse, error)

func (m reviewModel) Complete(ctx context.Context, req AgentRequest) (AgentResponse, error) {
	return m(ctx, req)
}

type reviewStore struct {
	Store
	t          *testing.T
	admitted   []string
	released   []string
	source     string
	policy     AdmissionPolicy
	admitErr   error
	releaseErr error
}

func (s *reviewStore) AdmitInvestigation(_ context.Context, id, source string, policy AdmissionPolicy) (AdmissionSnapshot, error) {
	s.admitted = append(s.admitted, id)
	s.source, s.policy = source, policy
	return AdmissionSnapshot{}, s.admitErr
}

func (s *reviewStore) ReleaseInvestigation(ctx context.Context, id string) (int, error) {
	if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil {
		s.t.Errorf("release needs a live, bounded context: %v", ctx.Err())
	}
	s.released = append(s.released, id)
	return 0, s.releaseErr
}

func TestCompleteReviewSharesAskAdmissionAndMakesOneToolFreeCall(t *testing.T) {
	store := &reviewStore{t: t}
	policy := AdmissionPolicy{AskPerMinute: 3, MaxConcurrent: 2, LeaseTTL: time.Minute, DailyMaxTokens: 5000, DailyMaxCostUSD: 1}
	service := &Service{store: store, agentBudget: defaultTestBudget(), admissionPolicy: policy}
	messages := []AgentMessage{{Role: "system", Content: "Review as JSON"}, {Role: "user", Content: "evidence"}}
	want := AgentResponse{Message: AgentMessage{Role: "assistant", Content: `{}`}, Usage: TokenUsage{TotalTokens: 120}}
	calls := 0
	service.agent = reviewModel(func(ctx context.Context, req AgentRequest) (AgentResponse, error) {
		calls++
		if len(store.admitted) != calls || len(store.released) != calls-1 || store.source != SourceHTTPAsk || store.policy != policy {
			t.Fatalf("model called outside shared ask admission: %+v", store)
		}
		if deadline, ok := ctx.Deadline(); !ok || ctx.Err() != nil || time.Until(deadline) > service.agentBudget.ModelTimeout {
			t.Fatalf("unexpected model deadline: %v", deadline)
		}
		if !reflect.DeepEqual(req.Messages, messages) || len(req.Tools) != 0 || req.ToolChoice != nil || req.MaxOutputTokens != 1024 || !reflect.DeepEqual(req.ResponseFormat, map[string]any{"type": "json_object"}) {
			t.Fatalf("unexpected request: %+v", req)
		}
		return want, nil
	})
	for range 2 {
		got, err := service.CompleteReview(t.Context(), messages)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("CompleteReview() = %+v, %v", got, err)
		}
	}
	if calls != 2 || store.admitted[0] == "" || store.admitted[0] == store.admitted[1] || !reflect.DeepEqual(store.released, store.admitted) {
		t.Fatalf("calls=%d admitted=%v released=%v", calls, store.admitted, store.released)
	}
}

func TestCompleteReviewDenialSkipsModelAndRelease(t *testing.T) {
	for _, reason := range []string{"rate_limit", "concurrency_limit", "daily_token_limit", "daily_cost_limit"} {
		t.Run(reason, func(t *testing.T) {
			denied := &AdmissionError{Reason: reason, RetryAfter: time.Minute}
			store := &reviewStore{t: t, admitErr: denied}
			service := &Service{store: store, agentBudget: defaultTestBudget()}
			_, err := service.CompleteReview(t.Context(), []AgentMessage{{Role: "user", Content: "review"}})
			if !errors.Is(err, denied) || len(store.released) != 0 {
				t.Fatalf("error=%v released=%v", err, store.released)
			}
		})
	}
}

func TestCompleteReviewReleasesAfterTimeoutAndCancellation(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(cause.Error(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			store := &reviewStore{t: t, releaseErr: errors.New("release failed")}
			service := &Service{store: store, agentBudget: defaultTestBudget()}
			service.agentBudget.ModelTimeout = 10 * time.Millisecond
			service.agent = reviewModel(func(modelCtx context.Context, _ AgentRequest) (AgentResponse, error) {
				if cause == context.Canceled {
					cancel()
				}
				<-modelCtx.Done()
				return AgentResponse{}, modelCtx.Err()
			})
			_, err := service.CompleteReview(ctx, []AgentMessage{{Role: "user", Content: "review"}})
			if !errors.Is(err, cause) || !errors.Is(err, store.releaseErr) || len(store.released) != 1 || store.released[0] != store.admitted[0] {
				t.Fatalf("error=%v admitted=%v released=%v", err, store.admitted, store.released)
			}
		})
	}
}

func TestCompleteReviewRespectsRemainingTokenBudget(t *testing.T) {
	store := &reviewStore{t: t}
	service := &Service{store: store, agentBudget: defaultTestBudget()}
	service.agentBudget.MaxTokens = 256
	service.agent = reviewModel(func(_ context.Context, req AgentRequest) (AgentResponse, error) {
		if req.MaxOutputTokens <= 0 || req.MaxOutputTokens+estimateRequestTokens(req) > service.agentBudget.MaxTokens {
			t.Fatalf("output limit = %d", req.MaxOutputTokens)
		}
		return AgentResponse{}, nil
	})
	messages := []AgentMessage{{Role: "user", Content: "review"}}
	if _, err := service.CompleteReview(t.Context(), messages); err != nil {
		t.Fatal(err)
	}
	service.agentBudget.MaxTokens = 1
	if _, err := service.CompleteReview(t.Context(), messages); err == nil || len(store.admitted) != 1 {
		t.Fatalf("over-budget input: err=%v admitted=%v", err, store.admitted)
	}
}
