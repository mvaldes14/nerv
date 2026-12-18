package mcp

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mvaldes14/nerv/internal/config"
)

func TestTransportFailureUsesSafeCategories(t *testing.T) {
	for _, tc := range []struct {
		err    error
		reason string
	}{
		{&net.DNSError{Name: "private.hostname"}, "dns_lookup_failed"},
		{&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}, "tls_verification_failed"},
		{tls.RecordHeaderError{}, "tls_handshake_failed"},
		{http.ErrSchemeMismatch, "https_endpoint_speaks_http"},
		{syscall.ECONNREFUSED, "connection_refused"},
		{context.DeadlineExceeded, "deadline_exceeded"},
		{errors.New("private error details"), "transport_error"},
	} {
		got := transportFailure(&url.Error{Op: "POST", URL: "https://private.hostname/mcp", Err: tc.err})
		if got.Error() != tc.reason {
			t.Errorf("want category %q, got %q", tc.reason, got.Error())
		}
	}
}

func TestInitializeDiagnosticsDistinguishStages(t *testing.T) {
	for _, tc := range []struct {
		name, tokenEnv, response, stage, reason string
		status                                  int
	}{
		{"missing token", "TEST_MCP_MISSING_TOKEN", "", "credentials", "missing_token", 0},
		{"version mismatch", "", `{"protocolVersion":"2025-11-25","capabilities":{"tools":{}}}`, "initialize", "protocol_version_mismatch", 0},
		{"no tools", "", `{"protocolVersion":"2025-06-18","capabilities":{}}`, "initialize", "missing_tools_capability", 0},
		{"notification rejected", "", `{"protocolVersion":"2025-06-18","capabilities":{"tools":{}}}`, "initialized_notification", "unexpected_http_status", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.tokenEnv != "" {
				t.Setenv(tc.tokenEnv, "")
			}
			p := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req request
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Errorf("decode request: %v", err)
					return
				}
				switch req.Method {
				case "initialize":
					rpc(w, req.ID, tc.response)
				case "notifications/initialized":
					w.WriteHeader(tc.status)
				default:
					t.Errorf("unexpected method %q", req.Method)
				}
			}))
			defer p.Close()
			s := newServer("obs", config.MCPServer{URL: p.URL, AllowInsecureHTTP: true, TokenEnv: tc.tokenEnv}, p.Client(), time.Second, 256)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			_, err := s.initialize(ctx, "")
			f := safeFailure(err)
			if err == nil || f.stage != tc.stage || f.reason != tc.reason || f.httpStatus != tc.status {
				t.Fatalf("wrong diagnostic: %+v", f)
			}
		})
	}
}

type stopAfterLog struct {
	bytes.Buffer
	stop context.CancelFunc
}

func (w *stopAfterLog) Write(p []byte) (int, error) {
	n, err := w.Buffer.Write(p)
	w.stop()
	return n, err
}

func TestDiscoveryLogsUsefulMetadataWithoutPayloads(t *testing.T) {
	const remotePrivate = "private-remote-error-or-cursor"
	for _, tc := range []struct {
		name    string
		respond func(http.ResponseWriter, request)
		want    map[string]any
	}{
		{"http-status", func(w http.ResponseWriter, _ request) {
			http.Error(w, remotePrivate, http.StatusUnauthorized)
		}, map[string]any{"stage": "list_tools", "reason": "unexpected_http_status", "http_status": float64(401), "page": float64(1)}},
		{"rpc-error", func(w http.ResponseWriter, req request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"error":{"code":-32603,"message":%q}}`, req.ID, remotePrivate)
		}, map[string]any{"reason": "json_rpc_error"}},
		{"page-limit", func(w http.ResponseWriter, req request) {
			rpc(w, req.ID, fmt.Sprintf(`{"tools":[],"nextCursor":%q}`, fmt.Sprintf("%s-%d", remotePrivate, req.ID)))
		}, map[string]any{"reason": "page_limit", "page": float64(maxPages), "limit": float64(maxPages)}},
		{"catalog-byte-limit-across-pages", func(w http.ResponseWriter, req request) {
			// Both responses fit individually but together exceed one catalog budget.
			rpc(w, req.ID, fmt.Sprintf(`{"tools":[],"nextCursor":%q,"padding":%q}`,
				fmt.Sprint(req.ID), strings.Repeat("x", catalogLimit/2)))
		}, map[string]any{"reason": "catalog_byte_limit", "limit": float64(catalogLimit), "page": float64(2)}},
		{"empty-after-filtering", func(w http.ResponseWriter, req request) {
			rpc(w, req.ID, toolList("other", testSchema))
		}, map[string]any{"msg": "MCP catalog has no usable tools", "listed_tools": float64(1), "usable_tools": float64(0), "missing_allowed_tools": float64(1), "rejected_allowed_tools": float64(0)}},
		{"approved-schema-rejected", func(w http.ResponseWriter, req request) {
			rpc(w, req.ID, toolList("search", `{"type":"object","$ref":"https://private-schema.example"}`))
		}, map[string]any{"msg": "MCP catalog has no usable tools", "missing_allowed_tools": float64(0), "rejected_allowed_tools": float64(1)}},
		{"ready", func(w http.ResponseWriter, req request) {
			rpc(w, req.ID, toolList("search", testSchema))
		}, map[string]any{"msg": "MCP catalog ready", "usable_tools": float64(1)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEST_MCP_TOKEN", testToken)
			p := peer(t, func(w http.ResponseWriter, _ *http.Request, req request) { tc.respond(w, req) })
			s := serverForPeer(p, 256, "search")
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			var logs stopAfterLog
			logs.stop = cancel
			s.run(ctx, slog.New(slog.NewJSONHandler(&logs, nil)))
			dec := json.NewDecoder(strings.NewReader(logs.String()))
			var got map[string]any
			if err := dec.Decode(&got); err != nil {
				t.Fatalf("expected catalog log: %v", err)
			}
			if tc.name == "approved-schema-rejected" {
				var rejected map[string]any
				if err := dec.Decode(&rejected); err != nil || rejected["msg"] != "MCP tool definition rejected" || rejected["tool"] != "search" || rejected["reason"] != "unsupported_schema_reference" || rejected["keyword"] != "$ref" {
					t.Fatalf("expected safe per-tool rejection: %v %v", rejected, err)
				}
			}
			if dec.More() {
				t.Fatal("unexpected additional diagnostic logs")
			}
			for k, want := range tc.want {
				if got[k] != want {
					t.Errorf("log attribute %q = %v, want %v", k, got[k], want)
				}
			}
			for _, value := range []string{testToken, testSession, remotePrivate, p.URL, "private-schema.example"} {
				if strings.Contains(logs.String(), value) {
					t.Error("discovery log leaked private data")
				}
			}
		})
	}
}
