package telemetry

import (
	"context"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

var (
	retentionRuns      metric.Int64Counter
	retentionDuration  metric.Float64Histogram
	retentionDeleted   metric.Int64Counter
	retentionProtected metric.Int64Counter
	retentionLast      metric.Int64Gauge
)

func configureRetentionMetrics() error {
	meter := otel.Meter(instrumentationName)
	var err error
	if retentionRuns, err = meter.Int64Counter("nerv.retention.executions", metric.WithUnit("{run}")); err != nil {
		return err
	}
	if retentionDuration, err = meter.Float64Histogram("nerv.retention.duration", metric.WithUnit("s")); err != nil {
		return err
	}
	if retentionDeleted, err = meter.Int64Counter("nerv.retention.deleted", metric.WithUnit("{record}")); err != nil {
		return err
	}
	if retentionProtected, err = meter.Int64Counter("nerv.retention.protected", metric.WithUnit("{investigation}")); err != nil {
		return err
	}
	retentionLast, err = meter.Int64Gauge("nerv.retention.last_success", metric.WithUnit("s"), metric.WithDescription("Unix timestamp of the last successful housekeeping run."))
	return err
}

func RecordRetention(ctx context.Context, mode, outcome string, elapsed time.Duration, deleted, protected map[string]int64) {
	if retentionRuns == nil {
		return
	}
	attrs := metric.WithAttributes(attribute.String("mode", mode), attribute.String("outcome", outcome))
	retentionRuns.Add(ctx, 1, attrs)
	retentionDuration.Record(ctx, elapsed.Seconds(), attrs)
	for category, n := range deleted {
		retentionDeleted.Add(ctx, n, metric.WithAttributes(attribute.String("category", category)))
	}
	for reason, n := range protected {
		retentionProtected.Add(ctx, n, metric.WithAttributes(attribute.String("reason", reason), attribute.String("mode", mode)))
	}
}

func RecordRetentionLastSuccess(ctx context.Context, last *time.Time) {
	if retentionLast != nil && last != nil {
		retentionLast.Record(ctx, last.Unix())
	}
}
