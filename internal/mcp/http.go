package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync/atomic"
)

const protocolVersion = "2025-06-18"

var (
	errProtocol = errors.New("invalid MCP response")
	errRemote   = errors.New("MCP request failed")
	errExpired  = errors.New("MCP session expired")
	errLimit    = errors.New("MCP response exceeds limit")
)

func newHTTPClient(transport http.RoundTripper) *http.Client {
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type session struct {
	client            *http.Client
	allowInsecureHTTP bool
	endpoint          string
	token             string
	id                string
	sequence          atomic.Uint64
	expired           atomic.Bool
}

type rpcRequest struct {
	Version string `json:"jsonrpc"`
	ID      uint64 `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	Version string         `json:"jsonrpc"`
	ID      uint64         `json:"id"`
	Method  string         `json:"method"`
	Result  jsontext.Value `json:"result"`
	Error   jsontext.Value `json:"error"`
}

func (s *session) post(ctx context.Context, method string, params any, limit int) (jsontext.Value, error) {
	return s.postBounded(ctx, method, params, &limit)
}

// postBounded charges bytes read (including JSON-RPC or SSE framing) to a
// budget shared by all pages of one discovery sweep.
func (s *session) postBounded(ctx context.Context, method string, params any, remaining *int) (jsontext.Value, error) {
	limit := *remaining
	msg := rpcRequest{Version: "2.0", Method: method, Params: params}
	if method != "notifications/initialized" {
		msg.ID = s.sequence.Add(1)
	}
	payload, err := json.Marshal(msg)
	if err != nil {
		return nil, errProtocol
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, errProtocol
	}
	if !s.setHeaders(req, method != "initialize") {
		return nil, &failure{reason: "transport_not_allowed", kind: errProtocol}
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := s.client.Do(req)
	if err != nil {
		return nil, transportFailure(err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound && s.id != "" {
		s.expired.Store(true)
		return nil, &failure{reason: "session_expired", httpStatus: res.StatusCode, kind: errExpired}
	}
	expectedStatus := http.StatusOK
	if msg.ID == 0 {
		expectedStatus = http.StatusAccepted
	}
	if res.StatusCode != expectedStatus {
		return nil, &failure{reason: "unexpected_http_status", httpStatus: res.StatusCode, kind: errRemote}
	}
	if msg.ID == 0 {
		return nil, nil
	}
	media, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil {
		return nil, &failure{reason: "unsupported_content_type", kind: errProtocol}
	}
	var reply rpcResponse
	switch media {
	case "application/json":
		data, readErr := io.ReadAll(io.LimitReader(res.Body, int64(limit)+1))
		*remaining -= min(len(data), limit)
		if len(data) > limit {
			return nil, &failure{reason: "response_byte_limit", limit: limit, kind: errLimit}
		}
		if readErr != nil {
			return nil, transportFailure(readErr)
		}
		if jsonv2.Unmarshal(data, &reply) != nil {
			return nil, errProtocol
		}
	case "text/event-stream":
		reply, err = readEventResponse(res.Body, remaining, msg.ID)
		if err != nil {
			return nil, err
		}
	default:
		return nil, &failure{reason: "unsupported_content_type", kind: errProtocol}
	}
	if reply.Version != "2.0" || reply.ID != msg.ID || reply.Method != "" || (reply.Error == nil) == (reply.Result == nil) {
		return nil, errProtocol
	}
	if reply.Error != nil {
		return nil, &failure{reason: "json_rpc_error", kind: errRemote}
	}
	if method == "initialize" {
		ids := res.Header.Values("Mcp-Session-Id")
		if len(ids) > 1 || len(ids) == 1 && !visibleASCII(ids[0], 512) {
			return nil, &failure{reason: "invalid_session_header", kind: errProtocol}
		}
		if len(ids) == 1 {
			s.id = ids[0]
		}
	}
	return reply.Result, nil
}

func readEventResponse(body io.Reader, remaining *int, id uint64) (rpcResponse, error) {
	limit := *remaining
	bounded := &io.LimitedReader{R: body, N: int64(limit)}
	defer func() { *remaining = int(bounded.N) }()
	reader := bufio.NewReader(bounded)
	var data bytes.Buffer
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if bounded.N == 0 {
				return rpcResponse{}, &failure{reason: "response_byte_limit", limit: limit, kind: errLimit}
			}
			if !errors.Is(err, io.EOF) {
				return rpcResponse{}, transportFailure(err)
			}
			return rpcResponse{}, errProtocol
		}
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if line == "" {
			if data.Len() == 0 {
				continue
			}
			var reply rpcResponse
			if jsonv2.Unmarshal(data.Bytes(), &reply) != nil || reply.Version != "2.0" {
				return rpcResponse{}, errProtocol
			}
			data.Reset()
			if reply.Method != "" {
				// No server-to-client capabilities were negotiated. Ignore
				// messages rather than executing them or following any links.
				continue
			}
			if reply.ID != id {
				return rpcResponse{}, errProtocol
			}
			return reply, nil
		}
		if field, value, _ := strings.Cut(line, ":"); field == "data" {
			data.WriteString(strings.TrimPrefix(value, " "))
			data.WriteByte('\n')
		}
	}
}

func (s *session) setHeaders(req *http.Request, initialized bool) bool {
	// Defense in depth: no bearer header on plaintext, even if an
	// invalid Config was constructed without the YAML loader.
	switch req.URL.Scheme {
	case "https":
		// TLS verification and redirect policy remain in the HTTP client.
	case "http":
		if !s.allowInsecureHTTP || s.token != "" {
			return false
		}
	default:
		return false
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	if initialized {
		req.Header.Set("MCP-Protocol-Version", protocolVersion)
		if s.id != "" {
			req.Header.Set("Mcp-Session-Id", s.id)
		}
	}
	return true
}

func (s *session) close(ctx context.Context) {
	if s.id == "" || s.expired.Load() {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, s.endpoint, nil)
	if err != nil {
		return
	}
	if !s.setHeaders(req, true) {
		// Session deletion is best effort and may be unsupported by the
		// peer. Never attempt cleanup over a disallowed transport.
		return
	}
	if res, err := s.client.Do(req); err == nil {
		res.Body.Close()
	}
}

func visibleASCII(value string, max int) bool {
	if len(value) == 0 || len(value) > max {
		return false
	}
	for i := range len(value) {
		if value[i] < 0x21 || value[i] > 0x7e {
			return false
		}
	}
	return true
}
