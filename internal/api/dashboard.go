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
	writeJSON(w, http.StatusOK, map[string]any{"settings": h.dashboardSettings, "usage": usage})
}
