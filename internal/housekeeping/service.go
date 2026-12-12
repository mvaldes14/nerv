// Package housekeeping schedules and reports application data retention.
package housekeeping

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/mvaldes14/nerv/internal/config"
	"github.com/mvaldes14/nerv/internal/store"
	"github.com/mvaldes14/nerv/internal/telemetry"
)

const dbosLimitation = "DBOS v1.8.0 DeleteWorkflows removes checkpoints and workflow-ID deduplication; workflow cleanup is deferred"

var ErrDisabled = errors.New("destructive retention requires retention.enabled: true")

type Store interface {
	RetentionStatus(context.Context, time.Duration) (store.RetentionReport, error)
	RunRetention(context.Context, time.Duration, int, bool) (store.RetentionReport, error)
}

type Service struct {
	Policy config.Retention
	Store  Store
	Logger *slog.Logger
}

type Report struct {
	store.RetentionReport
	Settings               config.RetentionSettings `json:"settings"`
	DryRun                 bool                     `json:"dry_run"`
	ConversationsAvailable bool                     `json:"conversations_available"`
	EligibleConversations  *int64                   `json:"eligible_conversations"`
	ConversationCutoff     *time.Time               `json:"conversation_cutoff"`
	DBOSCleanupAvailable   bool                     `json:"dbos_cleanup_available"`
	DBOSCleanupReason      string                   `json:"dbos_cleanup_reason"`
}

func (s Service) report(r store.RetentionReport, dryRun bool) Report {
	return Report{RetentionReport: r, Settings: s.Policy.Settings(), DryRun: dryRun, DBOSCleanupReason: dbosLimitation}
}

func (s Service) Status(ctx context.Context) (Report, error) {
	r, err := s.Store.RetentionStatus(ctx, s.Policy.Investigations)
	return s.report(r, false), err
}

func (s Service) Run(ctx context.Context, dryRun bool) (Report, error) {
	mode := "manual"
	if dryRun {
		mode = "dry_run"
	}
	return s.execute(ctx, mode, dryRun)
}

func (s Service) execute(ctx context.Context, mode string, dryRun bool) (Report, error) {
	if !dryRun && !s.Policy.Enabled {
		return s.report(store.RetentionReport{}, false), ErrDisabled
	}
	start := time.Now()
	r, err := s.Store.RunRetention(ctx, s.Policy.Investigations, s.Policy.BatchSize, dryRun)
	outcome, level := "success", slog.LevelInfo
	if err != nil {
		switch {
		case errors.Is(err, store.ErrRetentionBusy):
			outcome = "busy"
		case ctx.Err() != nil:
			outcome = "canceled"
		default:
			outcome, level = "failed", slog.LevelError
		}
	} else if s.Policy.Investigations == 0 {
		outcome = "category_disabled"
	}
	elapsed := time.Since(start)
	// Counters reflect committed batches even if a later batch is interrupted.
	obsCtx := context.WithoutCancel(ctx)
	telemetry.RecordRetention(obsCtx, mode, outcome, elapsed, r.Deleted, r.Protected)
	telemetry.RecordRetentionLastSuccess(obsCtx, r.LastSuccessAt)
	attrs := []any{"mode", mode, "outcome", outcome, "duration_ms", elapsed.Milliseconds(),
		"deleted", r.Deleted, "protected", r.Protected, "last_success_at", r.LastSuccessAt}
	// Do not log database error messages or details: they can embed row data.
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		attrs = append(attrs, "sqlstate", pgErr.Code)
	}
	s.Logger.Log(obsCtx, level, "retention execution", attrs...)
	return s.report(r, dryRun), err
}

// Schedule blocks until cancellation. A new interval starts after each pass,
// including failed passes; there is no catch-up loop or immediate retry.
func (s Service) Schedule(ctx context.Context) {
	if !s.Policy.Enabled || s.Policy.Investigations == 0 {
		return
	}
	if r, err := s.Status(ctx); err == nil {
		telemetry.RecordRetentionLastSuccess(ctx, r.LastSuccessAt)
	}
	timer := time.NewTimer(s.Policy.Interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if ctx.Err() != nil {
				return
			}
			_, _ = s.execute(ctx, "scheduled", false)
			timer.Reset(s.Policy.Interval)
		}
	}
}
