package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mvaldes14/nerv/internal/config"
	"github.com/mvaldes14/nerv/internal/investigation"
)

func TestInsecureHTTPRequiresOptInAndNeverSendsBearer(t *testing.T) {
	var requests atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "" {
			t.Error("sent Authorization over HTTP")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var req request
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("invalid MCP request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "initialize":
			rpc(w, req.ID, `{"protocolVersion":"2025-06-18","capabilities":{"tools":{}}}`)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			rpc(w, req.ID, toolList("search", testSchema))
		case "tools/call":
			rpc(w, req.ID, `{"structuredContent":{"value":42}}`)
		default:
			t.Errorf("unexpected method: %s", req.Method)
		}
	}))
	defer peer.Close()
	conf := config.MCPServer{URL: peer.URL, AllowedTools: []string{"search"}, Revision: "v1"}
	client := newHTTPClient(peer.Client().Transport)
	newObserver := func() *server { return newServer("obs", conf, client, time.Second, 1024) }

	if _, err := newObserver().initialize(t.Context(), ""); err == nil || requests.Load() != 0 {
		t.Fatal("made plaintext request without opt-in")
	}
	conf.AllowInsecureHTTP = true
	if _, err := newObserver().initialize(t.Context(), testToken); err == nil || requests.Load() != 0 {
		t.Fatal("made plaintext request with bearer credentials")
	}
	s := newObserver()
	conn, err := s.initialize(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.refresh(t.Context(), conn); err != nil {
		t.Fatal(err)
	}
	got := s.current.Load().registry.Execute(t.Context(), query("search", `{"query":"test"}`))
	if got.Outcome != investigation.EvidenceSuccess || requests.Load() != 4 {
		t.Fatalf("plaintext discovery and call did not succeed: %+v, requests=%d", got, requests.Load())
	}
}

func TestMCPHeadersAllowOnlyApprovedSchemes(t *testing.T) {
	for _, tc := range []struct {
		scheme, token  string
		insecure, want bool
	}{
		{"https", testToken, false, true},
		{"https", testToken, true, true},
		{"http", "", false, false},
		{"http", "", true, true},
		{"http", testToken, true, false},
		{"", "", true, false},
		{"ftp", "", true, false},
	} {
		req := &http.Request{URL: &url.URL{Scheme: tc.scheme}, Header: make(http.Header)}
		s := &session{allowInsecureHTTP: tc.insecure, token: tc.token}
		if got := s.setHeaders(req, true); got != tc.want || !tc.want && len(req.Header) != 0 {
			t.Errorf("scheme %q, insecure=%v, token set=%v: got allowed=%v, want %v", tc.scheme, tc.insecure, tc.token != "", got, tc.want)
		}
	}
}

func TestMCPCloseSkipsDisallowedTransport(t *testing.T) {
	peer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("sent session cleanup request on disallowed transport")
	}))
	defer peer.Close()
	for _, s := range []*session{
		{client: peer.Client(), endpoint: peer.URL, id: testSession},
		{client: peer.Client(), endpoint: peer.URL, id: testSession, allowInsecureHTTP: true, token: testToken},
	} {
		s.close(t.Context())
	}
}

func TestInsecureHTTPDoesNotBypassTLSVerification(t *testing.T) {
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("client accepted an untrusted TLS certificate")
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer peer.Close()
	conf := config.MCPServer{URL: peer.URL, AllowInsecureHTTP: true}
	s := newServer("obs", conf, newHTTPClient(http.DefaultTransport), time.Second, 1024)
	if _, err := s.initialize(t.Context(), ""); err == nil {
		t.Fatal("expected TLS verification failure")
	}
}
