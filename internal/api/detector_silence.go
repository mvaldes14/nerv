package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/mvaldes14/nerv/internal/investigation"
)

type detectorSilenceStore interface {
	GetDetectorSilence(context.Context) (investigation.DetectorSilence, error)
	SetDetectorSilence(context.Context, int, string) (investigation.DetectorSilence, error)
}

func (h *Handler) handleDetectorSilence(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.detectorSilence == nil {
		writeError(w, http.StatusServiceUnavailable, "detector silence unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	var status investigation.DetectorSilence
	var err error
	switch r.Method {
	case http.MethodGet:
		status, err = h.detectorSilence.GetDetectorSilence(ctx)
	case http.MethodPut:
		defer r.Body.Close()
		var req struct {
			Minutes int    `json:"minutes"`
			Reason  string `json:"reason"`
		}
		if err := decodeStrictJSON(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		req.Reason = strings.TrimSpace(req.Reason)
		if req.Minutes < 1 || req.Minutes > investigation.MaxDetectorSilenceMinutes || len(req.Reason) > investigation.MaxDetectorSilenceReasonBytes {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("minutes must be 1–%d and reason at most %d bytes", investigation.MaxDetectorSilenceMinutes, investigation.MaxDetectorSilenceReasonBytes))
			return
		}
		status, err = h.detectorSilence.SetDetectorSilence(ctx, req.Minutes, req.Reason)
	case http.MethodDelete:
		status, err = h.detectorSilence.SetDetectorSilence(ctx, 0, "")
	}
	if err != nil {
		h.logger.Warn("detector silence request failed", "error", err)
		writeError(w, http.StatusServiceUnavailable, "detector silence unavailable")
		return
	}
	writeJSON(w, http.StatusOK, status)
}
