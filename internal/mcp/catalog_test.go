package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mvaldes14/nerv/internal/config"
	"github.com/mvaldes14/nerv/internal/investigation"
)

const (
	testToken   = "mock-read-only-token"
	testSession = "mock-opaque-session"
	testSchema  = `{"type":"object","additionalProperties":false,"properties":{"query":{"type":"string","maxLength":20}},"required":["query"]}`
)

type request struct {
	ID     uint64          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func peer(t *testing.T, next func(http.ResponseWriter, *http.Request, request)) *httptest.Server {
	t.Helper()
	p := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && r.URL.Path == "/mcp" && r.Header.Get("Authorization") == "Bearer "+testToken &&
			r.Header.Get("Mcp-Session-Id") == testSession && r.Header.Get("MCP-Protocol-Version") == protocolVersion {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/mcp" || r.Header.Get("Authorization") != "Bearer "+testToken ||
			r.Header.Get("Accept") != "application/json, text/event-stream" {
			t.Errorf("unexpected MCP route or headers: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var req request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		if req.Method == "initialize" {
			if r.Header.Get("Mcp-Session-Id") != "" || !strings.Contains(string(req.Params), protocolVersion) {
				t.Error("bad initialize request")
			}
			w.Header().Set("Mcp-Session-Id", testSession)
			rpc(w, req.ID, `{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"mock","version":"1"}}`)
			return
		}
		if r.Header.Get("MCP-Protocol-Version") != protocolVersion || r.Header.Get("Mcp-Session-Id") != testSession {
			t.Error("missing negotiated version or session")
		}
		if req.Method == "notifications/initialized" {
			if req.ID != 0 {
				t.Error("initialized was not a notification")
			}
			w.WriteHeader(http.StatusAccepted)
			return
		}
		next(w, r, req)
	}))
	t.Cleanup(p.Close)
	return p
}

func serverForPeer(p *httptest.Server, limit int, allowed ...string) *server {
	return newServer("obs", config.MCPServer{URL: p.URL + "/mcp", TokenEnv: "TEST_MCP_TOKEN", Revision: "v1",
		AllowedTools: allowed, MaxOutputBytes: limit}, newHTTPClient(p.Client().Transport), 2*time.Second, 4096)
}

func discover(t *testing.T, s *server) *session {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	conn, err := s.initialize(ctx, testToken)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.refresh(ctx, conn); err != nil {
		t.Fatal(err)
	}
	return conn
}

func rpc(w http.ResponseWriter, id uint64, result string) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":%s}`, id, result)
}

func toolList(name, schema string) string {
	return fmt.Sprintf(`{"tools":[{"name":%q,"description":"Provider query","inputSchema":%s}]}`, name, schema)
}

func query(name, args string) investigation.ToolCall {
	return investigation.ToolCall{ID: "model-call", Type: "function", Function: investigation.ToolCallFunction{
		Name: "ext_obs_" + name, Arguments: args,
	}}
}

func TestDiscoveryAndCallOverStreamableHTTP(t *testing.T) {
	var calls atomic.Int32
	var lists atomic.Int32
	p := peer(t, func(w http.ResponseWriter, r *http.Request, req request) {
		switch req.Method {
		case "tools/list":
			lists.Add(1)
			if strings.Contains(string(req.Params), "page-2") {
				rpc(w, req.ID, fmt.Sprintf(`{"tools":[{"name":"search","inputSchema":%s},{"name":"unsupported","inputSchema":{"type":"object","$ref":"https://never-read.example"}}]}`, testSchema))
				return
			}
			rpc(w, req.ID, fmt.Sprintf(`{"nextCursor":"page-2","tools":[{"name":"unapproved","inputSchema":%s},{"name":"rounding","inputSchema":{"type":"object","properties":{"v":{"type":"integer","minimum":1.00000000000000001}},"additionalProperties":false}}]}`, testSchema))
		case "tools/call":
			calls.Add(1)
			if string(req.Params) != `{"arguments":{"query":"hello"},"name":"search"}` {
				t.Errorf("unexpected exact local name or arguments: %s", req.Params)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, ": heartbeat\r\n\r\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\r\n\r\n")
			fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%d,\r\ndata: \"result\":{\"content\":[{\"type\":\"text\",\"text\":\"metrics sample\"}],\"structuredContent\":{\"ok\":false,\"big\":9007199254740993}}}\r\n\r\n", req.ID)
			w.(http.Flusher).Flush()
			// Hold stream open: the client must return on the matching frame.
			<-r.Context().Done()
		default:
			t.Errorf("unexpected method: %s", req.Method)
		}
	})
	s := serverForPeer(p, 1024, "unsupported", "search", "rounding")
	discover(t, s)

	r := s.current.Load().registry
	defs := r.Definitions()
	if len(defs) != 1 || defs[0].Function.Name != "ext_obs_search" || lists.Load() != 2 {
		t.Fatalf("unexpected approved definitions or page count: %+v, %d", defs, lists.Load())
	}
	for _, call := range []investigation.ToolCall{query("unapproved", `{"query":"hello"}`), query("search", `{"query":"hello","extra":true}`)} {
		if got := r.Execute(t.Context(), call); got.Outcome == investigation.EvidenceSuccess {
			t.Fatalf("invalid call accepted: %+v", got)
		}
	}
	got := r.Execute(t.Context(), query("search", `{"query":"hello"}`))
	if got.Outcome != investigation.EvidenceSuccess || got.Name != "ext_obs_search" || got.CallID != "model-call" ||
		!strings.Contains(got.Content, "metrics sample") || !strings.Contains(got.Content, "9007199254740993") || calls.Load() != 1 {
		t.Fatalf("unexpected call result or count: %+v, %d", got, calls.Load())
	}
	if providers := available([]*server{s}, time.Now().Add(catalogTTL)); len(providers) != 0 {
		t.Fatal("expired catalog still exposed")
	}
}

func TestToolCallFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		want    investigation.EvidenceOutcome
		respond func(http.ResponseWriter, *http.Request, uint64)
	}{
		{"remote-error", investigation.EvidenceExecutionError, func(w http.ResponseWriter, _ *http.Request, id uint64) {
			rpc(w, id, `{"isError":true,"content":[{"type":"text","text":"secret remote error"}]}`)
		}},
		{"resource-link", investigation.EvidenceExecutionError, func(w http.ResponseWriter, _ *http.Request, id uint64) {
			rpc(w, id, `{"content":[{"type":"resource_link","uri":"https://never-read.example"}]}`)
		}},
		{"invalid-id", investigation.EvidenceExecutionError, func(w http.ResponseWriter, _ *http.Request, id uint64) {
			rpc(w, id+77, `{"structuredContent":{"value":1}}`)
		}},
		{"oversized", investigation.EvidenceUnavailable, func(w http.ResponseWriter, _ *http.Request, id uint64) {
			rpc(w, id, `{"structuredContent":{"value":"`+strings.Repeat("x", 2048)+`"}}`)
		}},
		{"expired", investigation.EvidenceUnavailable, func(w http.ResponseWriter, _ *http.Request, _ uint64) {
			w.WriteHeader(http.StatusNotFound)
		}},
		{"credential-echo", investigation.EvidenceExecutionError, func(w http.ResponseWriter, _ *http.Request, id uint64) {
			rpc(w, id, `{"structuredContent":{"value":"mock-\u006fpaque-session"}}`)
		}},
		{"duplicate-json", investigation.EvidenceExecutionError, func(w http.ResponseWriter, _ *http.Request, id uint64) {
			rpc(w, id, `{"isError":true,"isError":false,"structuredContent":{"value":1}}`)
		}},
		{"deadline", investigation.EvidenceTimeout, func(w http.ResponseWriter, r *http.Request, _ uint64) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := peer(t, func(w http.ResponseWriter, r *http.Request, req request) {
				if req.Method == "tools/list" {
					rpc(w, req.ID, toolList("search", testSchema))
					return
				}
				tc.respond(w, r, req.ID)
			})
			s := serverForPeer(p, 256, "search")
			discover(t, s)
			ctx := t.Context()
			if tc.name == "deadline" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 70*time.Millisecond)
				defer cancel()
			}
			got := s.current.Load().registry.Execute(ctx, query("search", `{"query":"x"}`))
			if got.Outcome != tc.want || strings.Contains(got.Content, "secret") || strings.Contains(got.Content, testSession) {
				t.Fatalf("bad failure result: %+v", got)
			}
			if tc.name == "expired" && len(available([]*server{s}, time.Now())) != 0 {
				t.Fatal("dead session remained eligible")
			}
		})
	}
}

func TestDiscoveryNeverPublishesInvalidOrPartialPages(t *testing.T) {
	for _, name := range []string{"repeated-cursor", "duplicate-tool", "page-limit"} {
		t.Run(name, func(t *testing.T) {
			var pages atomic.Int32
			p := peer(t, func(w http.ResponseWriter, _ *http.Request, req request) {
				page := pages.Add(1)
				switch name {
				case "repeated-cursor":
					rpc(w, req.ID, `{"tools":[],"nextCursor":"repeat"}`)
				case "duplicate-tool":
					rpc(w, req.ID, strings.TrimSuffix(toolList("search", testSchema), "}")+`,"nextCursor":"`+fmt.Sprint(page)+`"}`)
				default:
					rpc(w, req.ID, fmt.Sprintf(`{"tools":[],"nextCursor":%q}`, fmt.Sprint(page)))
				}
			})
			s := serverForPeer(p, 256, "search")
			conn, err := s.initialize(t.Context(), testToken)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.refresh(t.Context(), conn); err == nil || s.current.Load() != nil || pages.Load() > maxPages {
				t.Fatalf("partial pagination succeeded: err=%v pages=%d", err, pages.Load())
			}
		})
	}
}

type nativeTool struct{}

func (nativeTool) Definitions() []investigation.ToolDefinition {
	return []investigation.ToolDefinition{{Type: "function", Function: investigation.ToolFunction{Name: "list_pods"}}}
}

func (nativeTool) Execute(context.Context, investigation.ToolCall) investigation.ToolResult {
	panic("unexpected native execution")
}

func TestStartNativeCatalogNeverWaitsOrFollowsRedirects(t *testing.T) {
	var redirected atomic.Int32
	var initial atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Add(1) }))
	defer target.Close()
	native, err := investigation.NewToolRegistry(nativeTool{}, 1024)
	if err != nil {
		t.Fatal(err)
	}
	p := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		initial.Add(1)
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer p.Close()
	s := serverForPeer(p, 256, "search")
	t.Setenv("TEST_MCP_TOKEN", "")
	cfg := config.Config{MCPServers: map[string]config.MCPServer{"obs": s.settings}, AgentToolTimeout: time.Second, AgentMaxToolOutputBytes: 1024}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, enabled := range []bool{false, true} {
		cfg.MCPEnabled = enabled
		r, stop := Start(t.Context(), cfg, native, logger)
		if !reflect.DeepEqual(r.Definitions(), native.Definitions()) {
			t.Fatal("native catalog changed without MCP")
		}
		stop()
	}
	if initial.Load() != 0 {
		t.Fatal("missing credentials still generated a request")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := s.initialize(ctx, testToken); err == nil || initial.Load() != 1 || redirected.Load() != 0 {
		t.Fatalf("redirect was not refused cleanly: %v", err)
	}
}
