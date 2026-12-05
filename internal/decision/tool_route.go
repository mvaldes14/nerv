package decision

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/mvaldes14/nerv/internal/investigation"
)

type ToolRouteClient struct {
	baseURL string
	token   string
	name    string
	version string
	client  *http.Client
}

func NewToolRouteClient(baseURL, token, name, version string, timeout time.Duration) *ToolRouteClient {
	return &ToolRouteClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		name:    name,
		version: version,
		client:  &http.Client{Timeout: timeout},
	}
}

func (c *ToolRouteClient) Route(ctx context.Context, input investigation.ToolRouteRequest) (investigation.ToolRoute, error) {
	if c.baseURL == "" || c.name == "" || c.version == "" {
		return investigation.ToolRoute{}, fmt.Errorf("Decision Gateway URL, tool-route decision name, and version are required")
	}
	body, err := json.Marshal(input)
	if err != nil {
		return investigation.ToolRoute{}, fmt.Errorf("encode tool-route request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/v1/decisions/%s/versions/%s:execute", c.baseURL, url.PathEscape(c.name), url.PathEscape(c.version))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return investigation.ToolRoute{}, fmt.Errorf("create tool-route request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return investigation.ToolRoute{}, fmt.Errorf("call Decision Gateway tool route: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return investigation.ToolRoute{}, fmt.Errorf("Decision Gateway tool route returned %s: %s", resp.Status, strings.TrimSpace(string(message)))
	}
	var result qualityExecuteResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return investigation.ToolRoute{}, fmt.Errorf("decode Decision Gateway tool-route response: %w", err)
	}
	toolResult, ok := result.Results["tool"]
	if !ok || strings.TrimSpace(toolResult.Choice) == "" {
		return investigation.ToolRoute{}, fmt.Errorf("Decision Gateway tool-route response missing tool")
	}
	return investigation.ToolRoute{ToolName: toolResult.Choice, Provider: result.Provider, RequestID: result.RequestID}, nil
}
