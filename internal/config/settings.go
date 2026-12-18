package config

// FieldSource identifies where effective configuration came from.
type FieldSource string

const (
	SourceDefault FieldSource = "default"
	SourceFile    FieldSource = "file"
	SourceEnv     FieldSource = "env"
)

// SecretStatus deliberately exposes no secret value.
type SecretStatus struct {
	Configured bool `json:"configured"`
}

type MCPServerSettings struct {
	AllowInsecureHTTP bool         `json:"insecure"`
	Transport         string       `json:"transport"`
	URL               string       `json:"url"`
	Token             SecretStatus `json:"token"`
	AllowedTools      []string     `json:"allowed_tools"`
	TimeoutSeconds    int          `json:"timeout_seconds"`
	MaxOutputBytes    int          `json:"max_output_bytes"`
}

type Settings struct {
	Retention                     RetentionSettings            `json:"retention"`
	Version                       int                          `json:"version"`
	LLMProvider                   string                       `json:"llm_provider"`
	LLMModel                      string                       `json:"llm_model"`
	AgentMaxRounds                int                          `json:"agent_max_rounds"`
	AgentMaxToolCalls             int                          `json:"agent_max_tool_calls"`
	AgentMaxTokens                int                          `json:"agent_max_tokens"`
	AgentFinalAnswerReserveTokens int                          `json:"agent_final_answer_reserve_tokens"`
	AgentTimeout                  string                       `json:"agent_timeout"`
	MCPServers                    map[string]MCPServerSettings `json:"mcp_servers"`
	Provenance                    map[string]FieldSource       `json:"provenance"`
}

// SanitizedSettings returns an operational projection. It never serializes
// auth tokens, database URLs, private keys, or other secret-bearing fields.
func (c Config) SanitizedSettings() Settings {
	servers := make(map[string]MCPServerSettings, len(c.MCPServers))
	for name, server := range c.MCPServers {
		servers[name] = MCPServerSettings{
			AllowInsecureHTTP: server.AllowInsecureHTTP,
			Transport:         server.Transport,
			URL:               server.URL,
			Token:             SecretStatus{Configured: server.TokenEnv != ""},
			AllowedTools:      append([]string(nil), server.AllowedTools...),
			TimeoutSeconds:    server.TimeoutSeconds,
			MaxOutputBytes:    server.MaxOutputBytes,
		}
	}
	return Settings{
		Version:                       1,
		Retention:                     c.Retention.Settings(),
		LLMProvider:                   c.LLMProvider,
		LLMModel:                      c.LLMModel,
		AgentMaxRounds:                c.AgentMaxRounds,
		AgentMaxToolCalls:             c.AgentMaxToolCalls,
		AgentMaxTokens:                c.AgentMaxTokens,
		AgentFinalAnswerReserveTokens: c.AgentFinalAnswerReserveTokens,
		AgentTimeout:                  c.AgentTimeout.String(),
		MCPServers:                    servers,
		Provenance:                    map[string]FieldSource{},
	}
}
