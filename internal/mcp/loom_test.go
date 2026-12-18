package mcp

import (
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/mvaldes14/nerv/internal/investigation"
)

func TestLoomSearchSchemaCompatibility(t *testing.T) {
	// Core tools/list input from ClickHouse/loom bf9bf255abc5f4d4c861c4a8b66c5b1438fa6ead,
	// server/transport/mcp_tools.py:_synthetic_tool_descriptors_core.
	schema, err := os.ReadFile("testdata/loom-search-input.json")
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	p := peer(t, func(w http.ResponseWriter, _ *http.Request, req request) {
		switch req.Method {
		case "tools/list":
			rpc(w, req.ID, toolList("loom_search", string(schema)))
		case "tools/call":
			calls.Add(1)
			var call struct {
				Name      string                     `json:"name"`
				Arguments map[string]json.RawMessage `json:"arguments"`
			}
			if err := json.Unmarshal(req.Params, &call); err != nil || call.Name != "loom_search" || len(call.Arguments) != 2 {
				t.Errorf("unexpected provider call: %s (%v)", req.Params, err)
			}
			rpc(w, req.ID, `{"content":[{"type":"text","text":"synthetic search result"}]}`)
		}
	})
	s := serverForPeer(p, 1024, "loom_search")
	discover(t, s)
	current := s.current.Load()
	defs := current.registry.Definitions()
	if len(defs) != 1 || current.stats.rejected != 0 {
		t.Fatalf("Loom tool not admitted: %+v", current.stats)
	}
	params := defs[0].Function.Parameters
	topK := params["properties"].(map[string]any)["top_k"].(map[string]any)
	if !reflect.DeepEqual(topK["type"], []any{"integer", "string"}) || topK["anyOf"] != nil || params["additionalProperties"] != false {
		t.Fatalf("unexpected projection: %+v", params)
	}
	for _, tc := range []struct {
		args  string
		valid bool
	}{
		{`{"query":"prior decision","top_k":5}`, true},
		{`{"query":"prior decision","top_k":"5"}`, true},
		{`{"query":"prior decision","top_k":101}`, false},
		{`{"query":"prior decision","top_k":true}`, false},
		{`{"top_k":5}`, false},
		{`{"query":"prior decision","password":"never forward"}`, false},
	} {
		want := investigation.EvidenceInvalidArguments
		if tc.valid {
			want = investigation.EvidenceSuccess
		}
		call := query("loom_search", tc.args)
		if got := current.registry.Execute(t.Context(), call); got.Outcome != want {
			t.Errorf("%s: %s, want %s", tc.args, got.Outcome, want)
		}
		if kept := investigation.SanitizeToolArguments(call, defs); (len(kept) > 0) != tc.valid {
			t.Errorf("%s: unexpected persisted arguments: %s", tc.args, kept)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("dispatched %d calls, want 2", calls.Load())
	}
}
