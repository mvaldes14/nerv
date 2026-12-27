package investigation

import "time"

// DetectorSilence is the cluster-wide, time-limited pause for new autonomous
// Kubernetes/Flux investigations. It does not cancel already admitted work.
type DetectorSilence struct {
	Active bool       `json:"active"`
	Until  *time.Time `json:"until,omitempty"`
	Reason string     `json:"reason,omitempty"`
	// RemainingSeconds is measured by PostgreSQL, not the browser clock.
	RemainingSeconds int64 `json:"remaining_seconds,omitempty"`
}

const (
	MaxDetectorSilenceMinutes     = 24 * 60
	MaxDetectorSilenceReasonBytes = 256
	DetectorSilencedReason        = "detector_silenced"
)
