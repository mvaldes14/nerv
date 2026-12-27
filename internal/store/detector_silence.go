package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/mvaldes14/nerv/internal/investigation"
)

type silenceQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func readDetectorSilence(ctx context.Context, db silenceQueryer) (investigation.DetectorSilence, error) {
	var status investigation.DetectorSilence
	var until time.Time
	err := db.QueryRow(ctx, `SELECT expires_at, reason FROM nerv.detector_silence WHERE singleton AND expires_at > clock_timestamp()`).Scan(&until, &status.Reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return investigation.DetectorSilence{}, nil
	}
	if err != nil {
		return investigation.DetectorSilence{}, fmt.Errorf("read detector silence: %w", err)
	}
	status.Active = true
	status.Until = &until
	return status, nil
}

func (p *Postgres) GetDetectorSilence(ctx context.Context) (investigation.DetectorSilence, error) {
	return readDetectorSilence(ctx, p.pool)
}

// SetDetectorSilence replaces the current pause. A zero duration resumes
// detection. The same advisory lock used by admission orders these writes with
// new detector admission across replicas.
func (p *Postgres) SetDetectorSilence(ctx context.Context, minutes int, reason string) (investigation.DetectorSilence, error) {
	if minutes < 0 || minutes > investigation.MaxDetectorSilenceMinutes || len(reason) > investigation.MaxDetectorSilenceReasonBytes {
		return investigation.DetectorSilence{}, fmt.Errorf("invalid detector silence")
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return investigation.DetectorSilence{}, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('nerv-investigation-admission'))`); err != nil {
		return investigation.DetectorSilence{}, err
	}
	if minutes == 0 {
		_, err = tx.Exec(ctx, `DELETE FROM nerv.detector_silence WHERE singleton`)
	} else {
		_, err = tx.Exec(ctx, `
INSERT INTO nerv.detector_silence (singleton, expires_at, reason)
VALUES (true, clock_timestamp() + $1::integer * interval '1 minute', $2)
ON CONFLICT (singleton) DO UPDATE SET expires_at = EXCLUDED.expires_at, reason = EXCLUDED.reason`, minutes, reason)
	}
	if err != nil {
		return investigation.DetectorSilence{}, fmt.Errorf("write detector silence: %w", err)
	}
	status, err := readDetectorSilence(ctx, tx)
	if err != nil {
		return investigation.DetectorSilence{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return investigation.DetectorSilence{}, err
	}
	return status, nil
}
