package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mvaldes14/nerv/internal/investigation"
)

type fakeDetectorSilenceStore struct {
	status investigation.DetectorSilence
	err    error
	writes int
}

func (s *fakeDetectorSilenceStore) GetDetectorSilence(context.Context) (investigation.DetectorSilence, error) {
	return s.status, s.err
}

func (s *fakeDetectorSilenceStore) SetDetectorSilence(_ context.Context, minutes int, reason string) (investigation.DetectorSilence, error) {
	s.writes++
	if minutes == 0 {
		s.status = investigation.DetectorSilence{}
	} else {
		until := time.Now().Add(time.Duration(minutes) * time.Minute)
		s.status = investigation.DetectorSilence{Active: true, Until: &until, Reason: reason, RemainingSeconds: int64(minutes) * 60}
	}
	return s.status, s.err
}

func TestDetectorSilenceAPI(t *testing.T) {
	s := &fakeDetectorSilenceStore{}
	h := NewHandler(Dependencies{DetectorSilence: s, AuthToken: "secret", Service: &fakeInvestigationService{}})
	call := func(method, body string, auth bool, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "/api/detector-silence", strings.NewReader(body))
		if auth {
			req.Header.Set("Authorization", "Bearer secret")
		}
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		if out.Code != want {
			t.Fatalf("%s = %d, want %d: %s", method, out.Code, want, out.Body.String())
		}
		return out
	}
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		call(method, `{"minutes":60}`, false, http.StatusUnauthorized)
	}
	for _, body := range []string{`{}`, `{"minutes":0}`, `{"minutes":-1}`, `{"minutes":1441}`, `{"minutes":1.5}`, `{"minutes":30,"extra":true}`, `{"minutes":30} {}`, `{"minutes":30,"reason":"` + strings.Repeat("a", 257) + `"}`} {
		call(http.MethodPut, body, true, http.StatusBadRequest)
	}
	if s.writes != 0 {
		t.Fatalf("invalid or unauthorized writes: %d", s.writes)
	}
	read := func(out *httptest.ResponseRecorder) investigation.DetectorSilence {
		t.Helper()
		var state investigation.DetectorSilence
		if err := json.Unmarshal(out.Body.Bytes(), &state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	if read(call(http.MethodGet, "", true, http.StatusOK)).Active {
		t.Fatal("unexpected initial silence")
	}
	state := read(call(http.MethodPut, `{"minutes":60,"reason":"  reboot nodes  "}`, true, http.StatusOK))
	if !state.Active || state.Until == nil || state.Reason != "reboot nodes" || state.RemainingSeconds != 3600 {
		t.Fatalf("state = %+v", state)
	}
	if !read(call(http.MethodGet, "", true, http.StatusOK)).Active {
		t.Fatal("silence not visible")
	}
	for _, body := range []string{`{"minutes":15}`, `{"minutes":15,"reason":"   "}`} {
		if state := read(call(http.MethodPut, body, true, http.StatusOK)); !state.Active || state.Reason != "" {
			t.Fatalf("optional reason rejected or not normalized: %+v", state)
		}
	}
	if read(call(http.MethodDelete, "", true, http.StatusOK)).Active {
		t.Fatal("still silenced after resume")
	}
	s.err = errors.New("database unavailable")
	call(http.MethodGet, "", true, http.StatusServiceUnavailable)
}
