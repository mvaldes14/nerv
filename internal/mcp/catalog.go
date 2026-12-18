// Package mcp discovers and calls operator-approved, read-only MCP tools.
// It does not expose any other MCP capability to the model.
package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mvaldes14/nerv/internal/config"
	"github.com/mvaldes14/nerv/internal/investigation"
)

const (
	refreshInterval = 30 * time.Second
	catalogTTL      = 2 * time.Minute
	discoveryLimit  = 64 << 10 // Per response, including JSON-RPC or SSE framing.
	maxPages        = 4
	maxToolsPerPage = 64
	maxSchemaBytes  = 2048
	maxDescription  = 512
)

type catalog struct {
	registry *investigation.ToolRegistry
	session  *session
	expires  time.Time
	stats    catalogStats
}

type catalogStats struct {
	listed, usable, missing, rejected int
}

type server struct {
	name, revision string
	settings       config.MCPServer
	client         *http.Client
	timeout        time.Duration
	outputLimit    int
	current        atomic.Pointer[catalog]
}

// Start attaches a local catalog source and starts asynchronous refresh. No
// remote endpoint is needed to start investigations or check readiness.
func Start(parent context.Context, cfg config.Config, native *investigation.ToolRegistry, logger *slog.Logger) (*investigation.ToolRegistry, func()) {
	if !cfg.MCPEnabled {
		return native, func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.MaxResponseHeaderBytes = 16 << 10
	client := newHTTPClient(transport)
	var servers []*server
	var wg sync.WaitGroup
	for _, name := range slices.Sorted(maps.Keys(cfg.MCPServers)) {
		s := newServer(name, cfg.MCPServers[name], client, cfg.AgentToolTimeout, cfg.AgentMaxToolOutputBytes)
		servers = append(servers, s)
		wg.Go(func() { s.run(ctx, logger) })
	}
	return native.WithProviderSource(func() []*investigation.ToolRegistry {
			return available(servers, time.Now())
		}), func() {
			cancel()
			wg.Wait()
			transport.CloseIdleConnections()
		}
}

func available(servers []*server, now time.Time) []*investigation.ToolRegistry {
	var providers []*investigation.ToolRegistry
	for _, s := range servers {
		if current := s.current.Load(); current != nil && now.Before(current.expires) && !current.session.expired.Load() {
			providers = append(providers, current.registry)
		}
	}
	return providers
}

func newServer(name string, cfg config.MCPServer, client *http.Client, timeout time.Duration, outputLimit int) *server {
	limit := outputLimit
	if cfg.MaxOutputBytes > 0 {
		limit = min(limit, cfg.MaxOutputBytes)
	}
	if cfg.TimeoutSeconds > 0 {
		timeout = min(timeout, time.Duration(cfg.TimeoutSeconds)*time.Second)
	}
	cfg.AllowedTools = slices.Clone(cfg.AllowedTools)
	slices.Sort(cfg.AllowedTools)
	policy, _ := json.Marshal([]any{protocolVersion, cfg, timeout, limit, outputLimit})
	return &server{name: name, revision: fmt.Sprintf("%x", sha256.Sum256(policy)), settings: cfg, client: client,
		timeout: timeout, outputLimit: limit}
}

func (s *server) run(ctx context.Context, logger *slog.Logger) {
	var current *session
	closeSession := func() {
		if current != nil {
			closeCtx, cancel := context.WithTimeout(context.Background(), min(s.timeout, time.Second))
			current.close(closeCtx)
			cancel()
			current = nil
		}
	}
	defer func() {
		s.current.Store(nil)
		closeSession()
	}()
	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		refreshCtx, cancel := context.WithTimeout(ctx, min(s.timeout, 10*time.Second))
		token := os.Getenv(s.settings.TokenEnv)
		if current != nil && (current.expired.Load() || current.token != token) {
			s.current.Store(nil)
			closeSession()
		}
		previous := s.current.Load()
		var err error
		if current == nil {
			current, err = s.initialize(refreshCtx, token)
		}
		if err == nil {
			err = s.refresh(refreshCtx, current)
		}
		cancel()
		if err != nil {
			s.current.Store(nil)
			closeSession()
			if ctx.Err() == nil {
				logDiscoveryFailure(logger, s.name, err)
			}
		} else if published := s.current.Load(); previous == nil || previous.stats != published.stats {
			stats := published.stats
			level, msg := slog.LevelInfo, "MCP catalog ready"
			if stats.usable == 0 {
				level, msg = slog.LevelWarn, "MCP catalog has no usable tools"
			}
			logger.LogAttrs(ctx, level, msg, slog.String("server", s.name),
				slog.Int("listed_tools", stats.listed), slog.Int("usable_tools", stats.usable),
				slog.Int("missing_allowed_tools", stats.missing), slog.Int("rejected_allowed_tools", stats.rejected))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *server) initialize(ctx context.Context, token string) (*session, error) {
	if s.settings.TokenEnv != "" && !visibleASCII(token, 4096) {
		reason := "invalid_token"
		if token == "" {
			reason = "missing_token"
		}
		return nil, &failure{stage: "credentials", reason: reason, kind: errRemote}
	}
	conn := &session{client: s.client, endpoint: s.settings.URL, token: token, allowInsecureHTTP: s.settings.AllowInsecureHTTP}
	result, err := conn.post(ctx, "initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]string{"name": "nerv", "version": "1"},
	}, discoveryLimit)
	if err != nil {
		return nil, atStage("initialize", 0, err)
	}
	var hello struct {
		ProtocolVersion string `json:"protocolVersion"`
		Capabilities    struct {
			Tools map[string]any `json:"tools"`
		} `json:"capabilities"`
	}
	var reason string
	switch {
	case jsonv2.Unmarshal(result, &hello) != nil:
		reason = "invalid_response"
	case hello.ProtocolVersion != protocolVersion:
		reason = "protocol_version_mismatch"
	case hello.Capabilities.Tools == nil:
		reason = "missing_tools_capability"
	}
	if reason != "" {
		conn.close(ctx)
		return nil, &failure{stage: "initialize", reason: reason, kind: errProtocol}
	}
	if _, err := conn.post(ctx, "notifications/initialized", nil, 0); err != nil {
		conn.close(ctx)
		return nil, atStage("initialized_notification", 0, err)
	}
	return conn, nil
}

type listedTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema jsontext.Value `json:"inputSchema"`
}

func (s *server) refresh(ctx context.Context, conn *session) error {
	approved := make(map[string]bool, len(s.settings.AllowedTools))
	seenCursor := make(map[string]bool)
	executor := &executor{conn: conn, timeout: s.timeout, limit: s.outputLimit, names: approved}
	cursor := ""
	listed := 0
	for pageNumber := 1; pageNumber <= maxPages; pageNumber++ {
		params := map[string]string{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		result, err := conn.post(ctx, "tools/list", params, discoveryLimit)
		if err != nil {
			return atStage("list_tools", pageNumber, err)
		}
		var page struct {
			Tools      []listedTool `json:"tools"`
			NextCursor string       `json:"nextCursor"`
		}
		if jsonv2.Unmarshal(result, &page) != nil || page.Tools == nil {
			return atStage("list_tools", pageNumber, errProtocol)
		}
		if len(page.Tools) > maxToolsPerPage {
			return &failure{stage: "list_tools", page: pageNumber, reason: "tools_per_page_limit", limit: maxToolsPerPage, kind: errLimit}
		}
		listed += len(page.Tools)
		for _, tool := range page.Tools {
			if _, ok := slices.BinarySearch(s.settings.AllowedTools, tool.Name); !ok {
				continue
			}
			if _, exists := approved[tool.Name]; exists {
				return &failure{stage: "list_tools", page: pageNumber, reason: "duplicate_allowed_tool", kind: errProtocol}
			}
			approved[tool.Name] = false
			def, ok := s.definition(conn, tool)
			if ok {
				approved[tool.Name] = true
				executor.defs = append(executor.defs, def)
			}
		}
		if page.NextCursor == "" {
			slices.SortFunc(executor.defs, func(a, b investigation.ToolDefinition) int {
				return strings.Compare(a.Function.Name, b.Function.Name)
			})
			registry, err := investigation.NewToolRegistry(nil, s.outputLimit, investigation.ToolProvider{
				Namespace: s.name, Revision: s.revision, Executor: executor,
			})
			if err != nil {
				return &failure{stage: "list_tools", page: pageNumber, reason: "invalid_catalog", kind: errProtocol}
			}
			if ctx.Err() != nil {
				return atStage("list_tools", pageNumber, transportFailure(ctx.Err()))
			}
			if conn.expired.Load() {
				return atStage("list_tools", pageNumber, errExpired)
			}
			stats := catalogStats{listed: listed, usable: len(executor.defs),
				missing: len(s.settings.AllowedTools) - len(approved), rejected: len(approved) - len(executor.defs)}
			s.current.Store(&catalog{registry: registry, session: conn, expires: time.Now().Add(catalogTTL), stats: stats})
			return nil
		}
		if len(page.NextCursor) > 512 || seenCursor[page.NextCursor] {
			return &failure{stage: "list_tools", page: pageNumber, reason: "invalid_page_cursor", kind: errProtocol}
		}
		cursor = page.NextCursor
		seenCursor[cursor] = true
	}
	return &failure{stage: "list_tools", page: maxPages, reason: "page_limit", limit: maxPages, kind: errLimit}
}

func (s *server) definition(conn *session, tool listedTool) (investigation.ToolDefinition, bool) {
	if len(tool.InputSchema) == 0 || len(tool.InputSchema) > maxSchemaBytes || len(tool.Description) > maxDescription {
		return investigation.ToolDefinition{}, false
	}
	var schema map[string]any
	d := json.NewDecoder(bytes.NewReader(tool.InputSchema))
	d.UseNumber()
	if d.Decode(&schema) != nil || !investigation.SupportsProviderSchema(schema) {
		return investigation.ToolDefinition{}, false
	}
	def := investigation.ToolDefinition{Type: "function", Function: investigation.ToolFunction{
		Name: tool.Name, Description: tool.Description, Parameters: schema,
	}}
	encoded, _ := json.Marshal(def)
	return def, !conn.containsCredential(encoded)
}

func (s *session) containsCredential(encoded []byte) bool {
	for _, value := range []string{s.token, s.id} {
		if value == "" {
			continue
		}
		quoted, _ := json.Marshal(value)
		if bytes.Contains(encoded, quoted[1:len(quoted)-1]) {
			return true
		}
	}
	return false
}
