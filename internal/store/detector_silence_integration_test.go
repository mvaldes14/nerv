package store

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/mvaldes14/nerv/internal/investigation"
)

func TestDetectorSilenceAdmissionPersistenceAndExpiry(t *testing.T) {
	p := openIntegrationPostgres(t)
	ctx := context.Background()
	t.Cleanup(func() { _, _ = p.SetDetectorSilence(ctx, 0, "") })
	policy := investigation.AdmissionPolicy{MaxConcurrent: 10, LeaseTTL: time.Minute, AskPerMinute: 100, AlertPerMinute: 100, DetectorPerMinute: 100, DailyMaxTokens: 100000}
	if state, err := p.GetDetectorSilence(ctx); err != nil || state.Active {
		t.Fatalf("initial state %+v, err %v", state, err)
	}
	if _, err := p.AdmitInvestigation(ctx, "already-admitted", investigation.SourceKubernetesDetector, policy); err != nil {
		t.Fatal(err)
	}
	if state, err := p.SetDetectorSilence(ctx, 60, "node maintenance"); err != nil || !state.Active || state.Until == nil || state.RemainingSeconds <= 0 || state.RemainingSeconds > 3600 {
		t.Fatalf("set state %+v, err %v", state, err)
	}
	// A separate service connection sees the same durable silence.
	other, err := Connect(ctx, os.Getenv("NERV_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if state, err := other.GetDetectorSilence(ctx); err != nil || !state.Active || state.Reason != "node maintenance" {
		t.Fatalf("persisted state %+v, err %v", state, err)
	}
	_, err = other.AdmitInvestigation(ctx, "silenced", investigation.SourceKubernetesDetector, policy)
	var denied *investigation.AdmissionError
	if !errors.As(err, &denied) || denied.Reason != investigation.DetectorSilencedReason || denied.RetryAfter <= 0 {
		t.Fatalf("admission error = %v", err)
	}
	var active int
	if err := p.pool.QueryRow(ctx, `SELECT count(*) FROM nerv.investigation_admission_leases WHERE released_at IS NULL`).Scan(&active); err != nil || active != 1 {
		t.Fatalf("silence created or released a lease: active=%d err=%v", active, err)
	}
	for _, source := range []string{investigation.SourceHTTPAsk, investigation.SourceCLI, investigation.SourceHTTPAlert} {
		if _, err := other.AdmitInvestigation(ctx, "allowed-"+source, source, policy); err != nil {
			t.Fatalf("%s denied: %v", source, err)
		}
	}
	if _, err := p.pool.Exec(ctx, `UPDATE nerv.detector_silence SET expires_at = clock_timestamp() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if state, err := other.GetDetectorSilence(ctx); err != nil || state.Active {
		t.Fatalf("expired state %+v, err %v", state, err)
	}
	if _, err := other.AdmitInvestigation(ctx, "silenced", investigation.SourceKubernetesDetector, policy); err != nil {
		t.Fatalf("expired silence still blocks: %v", err)
	}
	if state, err := p.SetDetectorSilence(ctx, 15, "  \t "); err != nil || !state.Active || state.Reason != "" || state.RemainingSeconds <= 0 || state.RemainingSeconds > 900 {
		t.Fatalf("optional whitespace reason was not normalized: state %+v, err %v", state, err)
	}
	if state, err := other.SetDetectorSilence(ctx, 0, ""); err != nil || state.Active {
		t.Fatalf("resume state %+v, err %v", state, err)
	}
	if _, err := p.AdmitInvestigation(ctx, "after-resume", investigation.SourceKubernetesDetector, policy); err != nil {
		t.Fatalf("resume still blocks: %v", err)
	}
}
