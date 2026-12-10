package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mvaldes14/nerv/internal/config"
	"github.com/mvaldes14/nerv/internal/investigation"
)

func TestStatsReadOnlyAuthenticated(t *testing.T) {
	calls := 0
	remaining := int64(15)
	handler := NewHandler(Dependencies{
		Service: &fakeInvestigationService{}, AuthToken: "secret",
		Dashboard: func(context.Context) (investigation.DashboardUsage, error) {
			calls++
			return investigation.DashboardUsage{DailyTokens: 85, DailyTokenLimit: 100, RemainingTokens: &remaining}, nil
		},
		DashboardSettings: []config.OperationalSetting{{Group: "Admission", Key: "NERV_ADMISSION_DAILY_MAX_TOKENS", Value: 100}},
	})
	for _, tc := range []struct {
		method string
		token string
		status int
	}{
		{http.MethodGet, "", http.StatusUnauthorized},
		{http.MethodPost, "secret", http.StatusMethodNotAllowed},
		{http.MethodGet, "secret", http.StatusOK},
	} {
		req := httptest.NewRequest(tc.method, "/api/stats", nil)
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Fatalf("%s: got %d, want %d: %s", tc.method, w.Code, tc.status, w.Body.String())
		}
		if w.Code == http.StatusOK {
			var response struct {
				Usage investigation.DashboardUsage `json:"usage"`
				Settings []config.OperationalSetting `json:"settings"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if response.Usage.RemainingTokens == nil || *response.Usage.RemainingTokens != 15 || len(response.Settings) != 1 || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("unexpected stats response: %s", w.Body.String())
			}
		}
	}
	if calls != 1 {
		t.Fatalf("stats callback called %d times", calls)
	}
}

func TestStatsUnavailableDoesNotExposeInternalError(t *testing.T) {
	handler := NewHandler(Dependencies{
		AuthToken: "secret",
		Dashboard: func(context.Context) (investigation.DashboardUsage, error) {
			return investigation.DashboardUsage{}, errors.New("private database connection details")
		},
	})
	req := httptest.NewRequest(http.MethodGet, "/api/stats", nil)
	req.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), "private database") {
		t.Fatalf("unexpected response: %d %s", w.Code, w.Body.String())
	}
}
