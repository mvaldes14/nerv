package config

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"
)

const configFileEnv = "NERV_CONFIG_FILE"

var configLoadMu sync.Mutex

type MCPServer struct {
	Transport      string
	URL            string
	TokenEnv       string
	AllowedTools   []string
	TimeoutSeconds int
	MaxOutputBytes int
}

type mcpFileServer struct {
	Transport string `yaml:"transport"`
	URL       string `yaml:"url"`
	Auth      struct {
		TokenEnv string `yaml:"token_env"`
	} `yaml:"auth"`
	Tools struct {
		Allow []string `yaml:"allow"`
	} `yaml:"tools"`
	Timeout        string `yaml:"timeout"`
	MaxOutputBytes int    `yaml:"max_output_bytes"`
}

type configFile struct {
	Version int `yaml:"version"`
	LLM     struct {
		Provider string `yaml:"provider"`
		Endpoint string `yaml:"endpoint"`
		Model    string `yaml:"model"`
		Auth     struct {
			TokenEnv string `yaml:"token_env"`
		} `yaml:"auth"`
	} `yaml:"llm"`
	Agent struct {
		MaxRounds             int     `yaml:"max_rounds"`
		MaxToolCalls          int     `yaml:"max_tool_calls"`
		MaxTokens             int     `yaml:"max_tokens"`
		FinalAnswerReserve    int     `yaml:"final_answer_reserve_tokens"`
		Timeout               string  `yaml:"timeout"`
		ToolConcurrency       int     `yaml:"tool_concurrency"`
		ModelTimeout          string  `yaml:"model_timeout"`
		ToolTimeout           string  `yaml:"tool_timeout"`
		MaxEvidenceBytes      int     `yaml:"max_evidence_bytes"`
		MaxToolOutputBytes    int     `yaml:"max_tool_output_bytes"`
		MaxCostUSD            float64 `yaml:"max_cost_usd"`
		InputPricePerMillion  float64 `yaml:"input_price_per_million_tokens_usd"`
		OutputPricePerMillion float64 `yaml:"output_price_per_million_tokens_usd"`
	} `yaml:"agent"`
	HTTP struct {
		Timeout string `yaml:"timeout"`
	} `yaml:"http"`
	Notification struct {
		Debounce string `yaml:"debounce"`
	} `yaml:"notification"`
	MCP struct {
		Servers map[string]mcpFileServer `yaml:"servers"`
	} `yaml:"mcp"`
}

// loadYAMLDefaults loads non-secret YAML values as defaults for the existing
// environment-backed config. Explicit environment variables always win.
func loadYAMLDefaults() (map[string]MCPServer, func(), error) {
	path := strings.TrimSpace(os.Getenv(configFileEnv))
	if path == "" {
		return nil, func() {}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, func() {}, fmt.Errorf("read %s: %w", configFileEnv, err)
	}
	var file configFile
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	decoder.KnownFields(true)
	if err := decoder.Decode(&file); err != nil {
		return nil, func() {}, fmt.Errorf("parse %s: %w", configFileEnv, err)
	}
	if file.Version != 1 {
		return nil, func() {}, fmt.Errorf("%s version must be 1", configFileEnv)
	}

	previous := make(map[string]string)
	wasSet := make(map[string]bool)
	defaults := map[string]string{
		"NERV_LLM_PROVIDER":                              file.LLM.Provider,
		"NERV_AGENTGATEWAY_URL":                          file.LLM.Endpoint,
		"NERV_LLM_MODEL":                                 file.LLM.Model,
		"NERV_AGENT_MAX_ROUNDS":                          fmt.Sprint(file.Agent.MaxRounds),
		"NERV_AGENT_MAX_TOOL_CALLS":                      fmt.Sprint(file.Agent.MaxToolCalls),
		"NERV_AGENT_MAX_TOKENS":                          fmt.Sprint(file.Agent.MaxTokens),
		"NERV_AGENT_FINAL_ANSWER_RESERVE_TOKENS":         fmt.Sprint(file.Agent.FinalAnswerReserve),
		"NERV_AGENT_TIMEOUT":                             file.Agent.Timeout,
		"NERV_AGENT_TOOL_CONCURRENCY":                    fmt.Sprint(file.Agent.ToolConcurrency),
		"NERV_AGENT_MODEL_TIMEOUT":                       file.Agent.ModelTimeout,
		"NERV_AGENT_TOOL_TIMEOUT":                        file.Agent.ToolTimeout,
		"NERV_AGENT_MAX_EVIDENCE_BYTES":                  fmt.Sprint(file.Agent.MaxEvidenceBytes),
		"NERV_AGENT_MAX_TOOL_OUTPUT_BYTES":               fmt.Sprint(file.Agent.MaxToolOutputBytes),
		"NERV_AGENT_MAX_COST_USD":                        fmt.Sprint(file.Agent.MaxCostUSD),
		"NERV_AGENT_INPUT_PRICE_PER_MILLION_TOKENS_USD":  fmt.Sprint(file.Agent.InputPricePerMillion),
		"NERV_AGENT_OUTPUT_PRICE_PER_MILLION_TOKENS_USD": fmt.Sprint(file.Agent.OutputPricePerMillion),
		"NERV_HTTP_TIMEOUT":                              file.HTTP.Timeout,
		"NERV_NOTIFICATION_DEBOUNCE":                     file.Notification.Debounce,
	}
	// Empty YAML scalars mean omitted, not an override of built-in defaults.
	for key, val := range defaults {
		if val != "" && val != "0" {
			if _, present := os.LookupEnv(key); !present {
				previous[key], wasSet[key] = "", false
				if err := os.Setenv(key, val); err != nil {
					return nil, func() {}, err
				}
			}
		}
	}
	restore := func() {
		for key := range previous {
			if wasSet[key] {
				_ = os.Setenv(key, previous[key])
			} else {
				_ = os.Unsetenv(key)
			}
		}
	}
	if file.LLM.Auth.TokenEnv != "" {
		if _, present := os.LookupEnv("NERV_AGENTGATEWAY_TOKEN"); !present {
			token, present := os.LookupEnv(file.LLM.Auth.TokenEnv)
			if !present || token == "" {
				return nil, restore, fmt.Errorf("secret reference %q is not set", file.LLM.Auth.TokenEnv)
			}
			previous["NERV_AGENTGATEWAY_TOKEN"], wasSet["NERV_AGENTGATEWAY_TOKEN"] = "", false
			_ = os.Setenv("NERV_AGENTGATEWAY_TOKEN", token)
		}
	}

	servers := make(map[string]MCPServer, len(file.MCP.Servers))
	for name, server := range file.MCP.Servers {
		seconds := 0
		if server.Timeout != "" {
			duration, err := time.ParseDuration(server.Timeout)
			if err != nil || duration <= 0 || duration%time.Second != 0 {
				return nil, restore, fmt.Errorf("mcp.servers.%s.timeout must be a positive whole-second duration", name)
			}
			seconds = int(duration / time.Second)
		}
		if server.Transport != "streamable_http" {
			return nil, restore, fmt.Errorf("mcp.servers.%s.transport must be streamable_http", name)
		}
		parsedURL, err := url.Parse(server.URL)
		if err != nil || parsedURL.Scheme != "https" || parsedURL.Host == "" || parsedURL.User != nil {
			return nil, restore, fmt.Errorf("mcp.servers.%s.url must be an HTTPS URL without credentials", name)
		}
		if server.Auth.TokenEnv != "" {
			token, present := os.LookupEnv(server.Auth.TokenEnv)
			if !present || token == "" {
				return nil, restore, fmt.Errorf("secret reference %q is not set", server.Auth.TokenEnv)
			}
			_ = token
		}
		if server.MaxOutputBytes < 0 {
			return nil, restore, fmt.Errorf("mcp.servers.%s.max_output_bytes must not be negative", name)
		}
		servers[name] = MCPServer{Transport: server.Transport, URL: server.URL, TokenEnv: server.Auth.TokenEnv, AllowedTools: append([]string(nil), server.Tools.Allow...), TimeoutSeconds: seconds, MaxOutputBytes: server.MaxOutputBytes}
	}
	return servers, restore, nil
}
