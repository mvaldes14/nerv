package mcp

import (
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mvaldes14/nerv/internal/investigation"
)

func TestSigNozToolSchemaCompatibility(t *testing.T) {
	// Structural fixtures from SigNoz d7d39bdd53ec8d244b375f148a050d3e7662701d
	// tools/list registration. Prose descriptions are omitted from the checked-in
	// data. An optional export lets this test also exercise the exact wire schemas.
	path := "testdata/signoz-tool-inputs.json"
	if live := os.Getenv("NERV_SIGNOZ_SCHEMA_FIXTURE"); live != "" {
		path = live
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fixtures []struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		InputSchema map[string]any `json:"inputSchema"`
	}
	if err := json.Unmarshal(data, &fixtures); err != nil {
		t.Fatal(err)
	}
	var allowed []string
	for i := range fixtures {
		f := &fixtures[i]
		allowed = append(allowed, f.Name)
		if f.Description == "" {
			f.Description = strings.Repeat("d", 1000)
			for _, p := range f.InputSchema["properties"].(map[string]any) {
				p.(map[string]any)["description"] = strings.Repeat("x", 300)
			}
		}
	}
	list, err := json.Marshal(map[string]any{"tools": fixtures})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	p := peer(t, func(w http.ResponseWriter, _ *http.Request, req request) {
		switch req.Method {
		case "tools/list":
			rpc(w, req.ID, string(list))
		case "tools/call":
			calls.Add(1)
			if strings.Contains(string(req.Params), "searchContext") || strings.Contains(string(req.Params), "timeRange") {
				t.Error("unexpected searchContext or injected default in provider request")
			}
			rpc(w, req.ID, `{"content":[{"type":"text","text":"synthetic observation"}]}`)
		}
	})
	s := serverForPeer(p, 1024, allowed...)
	discover(t, s)
	registry := s.current.Load().registry
	defs := registry.Definitions()
	var got []string
	for _, def := range defs {
		got = append(got, def.Function.Name)
		schema := def.Function.Parameters
		if schema["additionalProperties"] != false || schema["properties"].(map[string]any)["searchContext"] != nil {
			t.Errorf("tool exposed an open object or searchContext: %q", def.Function.Name)
		}
	}
	want := []string{"ext_obs_signoz_query_metrics", "ext_obs_signoz_search_logs", "ext_obs_signoz_search_traces"}
	if !slices.Equal(got, want) {
		t.Fatalf("wrong admitted tools: %v, stats=%+v", got, s.current.Load().stats)
	}
	for _, tc := range []struct {
		tool, args string
		valid      bool
	}{
		{"signoz_query_metrics", `{"metricName":"test","start":100,"limit":"5","groupBy":["k8s.namespace.name"],"requestType":"scalar"}`, true},
		{"signoz_search_logs", `{"limit":5,"selectFields":"body","searchScope":"body"}`, true},
		{"signoz_search_traces", `{"error":true,"requestType":"trace"}`, true},
		{"signoz_search_traces", `{"error":"false","requestType":"raw"}`, true},
		{"signoz_query_metrics", `{"metricName":"test","functions":[{"name":"cutOffMin","args":[{"name":null,"value":2.5}]}]}`, true},
		{"signoz_query_metrics", `{"metricName":"test","functions":[{"name":"cutOffMin","args":[{"value":true}]}]}`, false},
		{"signoz_query_metrics", `{"metricName":"test","functions":[{"unknown":42}]}`, false},
		{"signoz_query_metrics", `{"limit":"5"}`, false},
		{"signoz_search_logs", `{"searchScope":"wrong-value"}`, false},
		{"signoz_search_logs", `{"selectFields":["body",1]}`, false},
		{"signoz_search_traces", `{"error":12}`, false},
		{"signoz_search_logs", `{"searchContext":"do not forward this"}`, false},
		{"signoz_search_logs", `{"api_token":"do not forward this"}`, false},
	} {
		call := query(tc.tool, tc.args)
		r := registry.Execute(t.Context(), call)
		if tc.valid && r.Outcome != investigation.EvidenceSuccess || !tc.valid && r.Outcome != investigation.EvidenceInvalidArguments {
			t.Errorf("%s %s: unexpected outcome %q", tc.tool, tc.args, r.Outcome)
		}
		if kept := investigation.SanitizeToolArguments(call, defs); tc.valid != (len(kept) != 0) {
			t.Errorf("%s %s: unexpected persisted argument validation", tc.tool, tc.args)
		}
	}
	if calls.Load() != 5 {
		t.Errorf("server received %d calls, want only 5 valid calls", calls.Load())
	}
}
