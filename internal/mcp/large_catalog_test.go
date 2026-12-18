package mcp

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestLargeCatalogRetainsOnlyAllowlistedTools(t *testing.T) {
	allow := []string{"metrics", "logs", "traces", "services", "alerts"}
	var payload strings.Builder
	payload.WriteString(`{"tools":[`)
	for i := range 1000 {
		if i > 0 {
			payload.WriteByte(',')
		}
		name := fmt.Sprintf("other_tool_%d", i)
		// Real schemas, not empty records: the page also exceeds the previous
		// 64 KiB discovery-response limit.
		if i >= 995 {
			name = allow[i-995]
		}
		fmt.Fprintf(&payload, `{"name":%q,"inputSchema":%s}`, name, testSchema)
	}
	payload.WriteString("]}")
	p := peer(t, func(w http.ResponseWriter, _ *http.Request, req request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":%s}\n\n", req.ID, payload.String())
	})
	s := serverForPeer(p, 1024, allow...)
	discover(t, s)
	got := s.current.Load()
	if got.stats != (catalogStats{listed: 1000, usable: 5}) {
		t.Fatalf("unexpected discovery counts: %+v", got.stats)
	}
	var names []string
	for _, def := range got.registry.Definitions() {
		names = append(names, def.Function.Name)
	}
	want := []string{"ext_obs_alerts", "ext_obs_logs", "ext_obs_metrics", "ext_obs_services", "ext_obs_traces"}
	if !slices.Equal(names, want) {
		t.Fatalf("unexpected model tool definitions: %v", names)
	}
}

func TestDiscoveryChecksLaterPagesAfterAllAllowedToolsSeen(t *testing.T) {
	p := peer(t, func(w http.ResponseWriter, _ *http.Request, req request) {
		result := toolList("search", testSchema)
		if !strings.Contains(string(req.Params), "last-page") {
			result = strings.TrimSuffix(result, "}") + `,"nextCursor":"last-page"}`
		}
		rpc(w, req.ID, result)
	})
	s := serverForPeer(p, 256, "search")
	conn, err := s.initialize(t.Context(), testToken)
	if err != nil {
		t.Fatal(err)
	}
	f := safeFailure(s.refresh(t.Context(), conn))
	if f.reason != "duplicate_allowed_tool" || f.page != 2 || s.current.Load() != nil {
		t.Fatalf("later duplicate was not rejected: %+v", f)
	}
}
