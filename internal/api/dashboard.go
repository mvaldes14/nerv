package api

import (
	"context"
	"net/http"
	"time"
)

func (h *Handler) getDashboard(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.dashboard == nil {
		writeError(w, http.StatusServiceUnavailable, "dashboard unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	usage, err := h.dashboard(ctx)
	if err != nil {
		h.logger.Warn("dashboard read failed", "error", err)
		writeError(w, http.StatusServiceUnavailable, "dashboard usage unavailable")
		return
	}
	response := map[string]any{"settings": h.dashboardSettings, "usage": usage}
	if h.detectorSilence != nil {
		silence, err := h.detectorSilence.GetDetectorSilence(ctx)
		if err != nil {
			h.logger.Warn("dashboard detector silence read failed", "error", err)
			response["detector_silence"] = nil
		} else {
			response["detector_silence"] = silence
		}
	}
	writeJSON(w, http.StatusOK, response)
}
