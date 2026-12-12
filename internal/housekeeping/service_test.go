package housekeeping

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/mvaldes14/nerv/internal/config"
	"github.com/mvaldes14/nerv/internal/store"
)

type retentionTestStore struct {
	calls chan time.Time
}

func (s retentionTestStore) RetentionStatus(context.Context, time.Duration) (store.RetentionReport, error) {
	return store.RetentionReport{}, nil
}

func (s retentionTestStore) RunRetention(ctx context.Context, _ time.Duration, _ int, _ bool) (store.RetentionReport, error) {
	select {
	case s.calls <- time.Now():
	case <-ctx.Done():
	}
	return store.RetentionReport{}, errors.New("injected retention failure")
}

func TestScheduleRetriesOnNextInterval(t *testing.T) {
	const interval = 20 * time.Millisecond
	calls := make(chan time.Time)
	s := Service{
		Policy: config.Retention{Enabled: true, Interval: interval, Investigations: time.Hour, BatchSize: 1},
		Store:  retentionTestStore{calls: calls},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	start := time.Now()
	go func() { defer close(done); s.Schedule(ctx) }()
	prev := start
	for range 2 {
		select {
		case at := <-calls:
			if at.Sub(prev) < interval {
				t.Fatalf("executed after %s, want at least %s", at.Sub(prev), interval)
			}
			prev = at
		case <-time.After(time.Second):
			t.Fatal("retention did not run on schedule")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("scheduler did not stop")
	}
}

func TestDestructiveRetentionRequiresOptIn(t *testing.T) {
	// No store: disabled retention must not even attempt a storage call.
	s := Service{}
	s.Schedule(context.Background())
	if _, err := s.Run(context.Background(), false); !errors.Is(err, ErrDisabled) {
		t.Fatalf("expected disabled error, got %v", err)
	}
}
