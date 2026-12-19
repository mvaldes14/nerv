package config

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/mvaldes14/nerv/internal/remediation"
	"go.yaml.in/yaml/v3"
)

const configFileEnv = "NERV_CONFIG_FILE"

type MCPServer struct {
	AllowInsecureHTTP bool `json:",omitempty"`
	Revision          string
	Transport         string
	URL               string
	TokenEnv          string
	AllowedTools      []string
	TimeoutSeconds    int
	MaxOutputBytes    int
}

type yamlAuth struct {
	TokenEnv *string `yaml:"token_env"`
}
type yamlMCPServer struct {
	AllowInsecureHTTP bool     `yaml:"insecure"`
	Revision          string   `yaml:"revision"`
	Transport         *string  `yaml:"transport"`
	URL               *string  `yaml:"url"`
	Auth              yamlAuth `yaml:"auth"`
	Tools             struct {
		Allow []string `yaml:"allow"`
	} `yaml:"tools"`
	Timeout        *string `yaml:"timeout"`
	MaxOutputBytes *int    `yaml:"max_output_bytes"`
}
type yamlResource struct {
	APIVersion *string `yaml:"api_version"`
	Kind       *string `yaml:"kind"`
	Namespace  *string `yaml:"namespace"`
	Name       *string `yaml:"name"`
}
type yamlTarget struct {
	ID       *string      `yaml:"id"`
	Path     *string      `yaml:"path"`
	Resource yamlResource `yaml:"resource"`
}
type configFile struct {
	Version   *int          `yaml:"version"`
	Retention yamlRetention `yaml:"retention"`
	Server    struct {
		Addr        *string `yaml:"addr"`
		HTTPTimeout *string `yaml:"http_timeout"`
	} `yaml:"server"`
	Database struct {
		URLFromEnv *string `yaml:"url_env"`
		Kubeconfig *string `yaml:"kubeconfig"`
	} `yaml:"database"`
	LLM struct {
		Provider      *string  `yaml:"provider"`
		Endpoint      *string  `yaml:"endpoint"`
		Model         *string  `yaml:"model"`
		FallbackModel *string  `yaml:"fallback_model"`
		Auth          yamlAuth `yaml:"auth"`
	} `yaml:"llm"`
	Agent struct {
		MaxRounds             *int     `yaml:"max_rounds"`
		MaxToolCalls          *int     `yaml:"max_tool_calls"`
		MaxTokens             *int     `yaml:"max_tokens"`
		FinalAnswerReserve    *int     `yaml:"final_answer_reserve_tokens"`
		Timeout               *string  `yaml:"timeout"`
		ToolConcurrency       *int     `yaml:"tool_concurrency"`
		ModelTimeout          *string  `yaml:"model_timeout"`
		ToolTimeout           *string  `yaml:"tool_timeout"`
		MaxEvidenceBytes      *int     `yaml:"max_evidence_bytes"`
		MaxToolOutputBytes    *int     `yaml:"max_tool_output_bytes"`
		MaxCostUSD            *float64 `yaml:"max_cost_usd"`
		InputPricePerMillion  *float64 `yaml:"input_price_per_million_tokens_usd"`
		OutputPricePerMillion *float64 `yaml:"output_price_per_million_tokens_usd"`
	} `yaml:"agent"`
	Admission struct {
		MaxConcurrent     *int     `yaml:"max_concurrent"`
		LeaseTTL          *string  `yaml:"lease_ttl"`
		AskPerMinute      *int     `yaml:"ask_per_minute"`
		AlertPerMinute    *int     `yaml:"alert_per_minute"`
		DetectorPerMinute *int     `yaml:"detector_per_minute"`
		DailyMaxTokens    *int     `yaml:"daily_max_tokens"`
		DailyMaxCostUSD   *float64 `yaml:"daily_max_cost_usd"`
	} `yaml:"admission"`
	Detection struct {
		Enabled               *bool     `yaml:"enabled"`
		FluxEnabled           *bool     `yaml:"flux_enabled"`
		Persistence           *string   `yaml:"persistence"`
		Cooldown              *string   `yaml:"cooldown"`
		Resync                *string   `yaml:"resync"`
		Workers               *int      `yaml:"workers"`
		QueueCapacity         *int      `yaml:"queue_capacity"`
		RestartThreshold      *int      `yaml:"restart_threshold"`
		RestartWindow         *string   `yaml:"restart_window"`
		Namespaces            *[]string `yaml:"namespaces"`
		MaintenanceAnnotation *string   `yaml:"maintenance_annotation"`
	} `yaml:"detection"`
	Notification struct {
		Debounce *string `yaml:"debounce"`
	} `yaml:"notification"` // v1 compatibility alias
	Notifications struct {
		GotifyURL      *string `yaml:"gotify_url"`
		UIURL          *string `yaml:"ui_url"`
		Debounce       *string `yaml:"debounce"`
		GotifyTokenEnv *string `yaml:"gotify_token_env"`
	} `yaml:"notifications"`
	Remediation struct {
		Executor         *string       `yaml:"executor"`
		Repository       *string       `yaml:"repository"`
		Targets          *[]yamlTarget `yaml:"targets"`
		GitHubBaseBranch *string       `yaml:"github_base_branch"`
		GitHubAPIURL     *string       `yaml:"github_api_url"`
		GitHubApp        struct {
			AppID          *string `yaml:"app_id"`
			InstallationID *string `yaml:"installation_id"`
		} `yaml:"github_app"`
	} `yaml:"remediation"`
	Telemetry struct {
		OTLPEndpoint *string `yaml:"otlp_endpoint"`
		OTLPInsecure *bool   `yaml:"otlp_insecure"`
	} `yaml:"telemetry"`
	HTTP struct {
		Timeout *string `yaml:"timeout"`
	} `yaml:"http"` // v1 compatibility alias
	MCP struct {
		Enabled *bool                    `yaml:"enabled"`
		Servers map[string]yamlMCPServer `yaml:"servers"`
	} `yaml:"mcp"`
}

func readConfigFile(path string) (*configFile, map[string]MCPServer, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("read config file %q: %w", path, err)
	}
	var file configFile
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	decoder.KnownFields(true)
	if err := decoder.Decode(&file); err != nil {
		return nil, nil, fmt.Errorf("parse config file %q: %w", path, err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return nil, nil, fmt.Errorf("parse config file %q: multiple YAML documents are not supported", path)
		}
		return nil, nil, fmt.Errorf("parse config file %q: %w", path, err)
	}
	if file.Version == nil || *file.Version != 1 {
		return nil, nil, fmt.Errorf("config.version must be 1")
	}
	enabled := valueOr(file.MCP.Enabled, false)
	if enabled && (len(file.MCP.Servers) == 0 || len(file.MCP.Servers) > 4) {
		return nil, nil, fmt.Errorf("mcp.enabled requires 1–4 configured servers")
	}
	servers := make(map[string]MCPServer, len(file.MCP.Servers))
	for name, item := range file.MCP.Servers {
		transport, endpoint := valueOr(item.Transport, ""), valueOr(item.URL, "")
		if transport != "streamable_http" {
			return nil, nil, fmt.Errorf("mcp.servers.%s.transport must be streamable_http", name)
		}
		parsedURL, err := url.Parse(endpoint)
		if err != nil || parsedURL.Hostname() == "" || parsedURL.User != nil ||
			(parsedURL.Scheme != "https" && parsedURL.Scheme != "http") {
			return nil, nil, fmt.Errorf("mcp.servers.%s.url must be an HTTP(S) URL without credentials", name)
		}
		tokenEnv := valueOr(item.Auth.TokenEnv, "")
		if parsedURL.Scheme == "http" {
			if !item.AllowInsecureHTTP {
				return nil, nil, fmt.Errorf("mcp.servers.%s.url requires HTTPS unless insecure is true", name)
			}
			if tokenEnv != "" {
				return nil, nil, fmt.Errorf("mcp.servers.%s.auth.token_env requires HTTPS", name)
			}
		}
		if parsedURL.RawQuery != "" || parsedURL.ForceQuery || strings.Contains(endpoint, "#") {
			return nil, nil, fmt.Errorf("mcp server %q URL must not contain a query or fragment", name)
		}
		if enabled {
			if !validMCPPolicy(name, item.Revision, item.Tools.Allow) {
				return nil, nil, fmt.Errorf("mcp server %q requires a valid namespace, policy revision and a non-empty list of unique tool names", name)
			}
		}
		timeoutSeconds := 0
		if item.Timeout != nil {
			duration, err := time.ParseDuration(*item.Timeout)
			if err != nil || duration <= 0 || duration%time.Second != 0 {
				return nil, nil, fmt.Errorf("mcp.servers.%s.timeout must be a positive whole-second duration", name)
			}
			timeoutSeconds = int(duration / time.Second)
		}
		maxOutputBytes := valueOr(item.MaxOutputBytes, 0)
		if maxOutputBytes < 0 || enabled && maxOutputBytes > 0 && maxOutputBytes < 256 {
			return nil, nil, fmt.Errorf("mcp.servers.%s.max_output_bytes must be zero (inherit) or at least 256 bytes when enabled", name)
		}
		servers[name] = MCPServer{AllowInsecureHTTP: item.AllowInsecureHTTP, Revision: item.Revision, Transport: transport, URL: endpoint, TokenEnv: tokenEnv, AllowedTools: append([]string(nil), item.Tools.Allow...), TimeoutSeconds: timeoutSeconds, MaxOutputBytes: maxOutputBytes}
	}
	return &file, servers, nil
}

var (
	mcpNamespace = regexp.MustCompile("^[a-z][a-z0-9]{0,23}$")
	mcpRevision  = regexp.MustCompile("^[A-Za-z0-9_-]{1,96}$")
	mcpToolName  = regexp.MustCompile("^[A-Za-z0-9_-]+$")
)

func validMCPPolicy(namespace, revision string, allowed []string) bool {
	if !mcpNamespace.MatchString(namespace) || !mcpRevision.MatchString(revision) || len(allowed) == 0 {
		return false
	}
	seen := make(map[string]bool, len(allowed))
	for _, name := range allowed {
		if !mcpToolName.MatchString(name) || len("ext_"+namespace+"_"+name) > 64 || seen[name] {
			return false
		}
		seen[name] = true
	}
	return true
}

func applyConfigFile(cfg *Config, file *configFile, mcp map[string]MCPServer) error {
	if file == nil {
		return nil
	}
	setString := func(dst *string, value *string, env string) {
		if value != nil && !legacySet(env) {
			*dst = *value
		}
	}
	setInt := func(dst *int, value *int, env string) {
		if value != nil && !legacySet(env) {
			*dst = *value
		}
	}
	setFloat := func(dst *float64, value *float64, env string) {
		if value != nil && !legacySet(env) {
			*dst = *value
		}
	}
	setBool := func(dst *bool, value *bool, env string) {
		if value != nil && !legacySet(env) {
			*dst = *value
		}
	}
	setDuration := func(dst *time.Duration, value *string, env, path string) error {
		if value == nil || legacySet(env) {
			return nil
		}
		d, err := time.ParseDuration(*value)
		if err != nil {
			return fmt.Errorf("%s: invalid duration %q", path, *value)
		}
		*dst = d
		return nil
	}
	setString(&cfg.Addr, file.Server.Addr, "NERV_ADDR")
	setString(&cfg.Kubeconfig, file.Database.Kubeconfig, "KUBECONFIG")
	setString(&cfg.LLMProvider, file.LLM.Provider, "NERV_LLM_PROVIDER")
	// LoadFile already resolved the canonical and legacy environment aliases.
	// Either nonempty value overrides the corresponding YAML setting.
	if cfg.LLMEndpoint == "" {
		cfg.LLMEndpoint = valueOr(file.LLM.Endpoint, "")
	}
	setString(&cfg.LLMModel, file.LLM.Model, "NERV_LLM_MODEL")
	setTrimmedString(&cfg.LLMFallbackModel, file.LLM.FallbackModel, "NERV_LLM_FALLBACK_MODEL")
	if tokenEnv := valueOr(file.LLM.Auth.TokenEnv, ""); tokenEnv != "" && cfg.LLMToken == "" {
		token := os.Getenv(tokenEnv)
		if token == "" {
			return fmt.Errorf("secret reference %q is not set", tokenEnv)
		}
		cfg.LLMToken = token
	}
	setInt(&cfg.AgentMaxRounds, file.Agent.MaxRounds, "NERV_AGENT_MAX_ROUNDS")
	setInt(&cfg.AgentMaxToolCalls, file.Agent.MaxToolCalls, "NERV_AGENT_MAX_TOOL_CALLS")
	setInt(&cfg.AgentMaxTokens, file.Agent.MaxTokens, "NERV_AGENT_MAX_TOKENS")
	setInt(&cfg.AgentFinalAnswerReserveTokens, file.Agent.FinalAnswerReserve, "NERV_AGENT_FINAL_ANSWER_RESERVE_TOKENS")
	setInt(&cfg.AgentToolConcurrency, file.Agent.ToolConcurrency, "NERV_AGENT_TOOL_CONCURRENCY")
	setInt(&cfg.AgentMaxEvidenceBytes, file.Agent.MaxEvidenceBytes, "NERV_AGENT_MAX_EVIDENCE_BYTES")
	setInt(&cfg.AgentMaxToolOutputBytes, file.Agent.MaxToolOutputBytes, "NERV_AGENT_MAX_TOOL_OUTPUT_BYTES")
	setFloat(&cfg.AgentMaxCostUSD, file.Agent.MaxCostUSD, "NERV_AGENT_MAX_COST_USD")
	setFloat(&cfg.AgentInputPricePerMTokens, file.Agent.InputPricePerMillion, "NERV_AGENT_INPUT_PRICE_PER_MILLION_TOKENS_USD")
	setFloat(&cfg.AgentOutputPricePerMTokens, file.Agent.OutputPricePerMillion, "NERV_AGENT_OUTPUT_PRICE_PER_MILLION_TOKENS_USD")
	for _, item := range []struct {
		dst       *time.Duration
		value     *string
		env, path string
	}{
		{&cfg.AgentTimeout, file.Agent.Timeout, "NERV_AGENT_TIMEOUT", "agent.timeout"},
		{&cfg.AgentModelTimeout, file.Agent.ModelTimeout, "NERV_AGENT_MODEL_TIMEOUT", "agent.model_timeout"},
		{&cfg.AgentToolTimeout, file.Agent.ToolTimeout, "NERV_AGENT_TOOL_TIMEOUT", "agent.tool_timeout"},
	} {
		if err := setDuration(item.dst, item.value, item.env, item.path); err != nil {
			return err
		}
	}
	setInt(&cfg.AdmissionMaxConcurrent, file.Admission.MaxConcurrent, "NERV_ADMISSION_MAX_CONCURRENT")
	setInt(&cfg.AdmissionAskPerMinute, file.Admission.AskPerMinute, "NERV_ADMISSION_ASK_PER_MINUTE")
	setInt(&cfg.AdmissionAlertPerMinute, file.Admission.AlertPerMinute, "NERV_ADMISSION_ALERT_PER_MINUTE")
	setInt(&cfg.AdmissionDetectorPerMinute, file.Admission.DetectorPerMinute, "NERV_ADMISSION_DETECTOR_PER_MINUTE")
	setInt(&cfg.AdmissionDailyMaxTokens, file.Admission.DailyMaxTokens, "NERV_ADMISSION_DAILY_MAX_TOKENS")
	setFloat(&cfg.AdmissionDailyMaxCostUSD, file.Admission.DailyMaxCostUSD, "NERV_ADMISSION_DAILY_MAX_COST_USD")
	if err := setDuration(&cfg.AdmissionLeaseTTL, file.Admission.LeaseTTL, "NERV_ADMISSION_LEASE_TTL", "admission.lease_ttl"); err != nil {
		return err
	}
	setBool(&cfg.DetectionEnabled, file.Detection.Enabled, "NERV_DETECTION_ENABLED")
	setBool(&cfg.DetectionFluxEnabled, file.Detection.FluxEnabled, "NERV_DETECTION_FLUX_ENABLED")
	for _, item := range []struct {
		dst       *time.Duration
		value     *string
		env, path string
	}{
		{&cfg.DetectionPersistence, file.Detection.Persistence, "NERV_DETECTION_PERSISTENCE", "detection.persistence"},
		{&cfg.DetectionCooldown, file.Detection.Cooldown, "NERV_DETECTION_COOLDOWN", "detection.cooldown"},
		{&cfg.DetectionResync, file.Detection.Resync, "NERV_DETECTION_RESYNC", "detection.resync"},
		{&cfg.DetectionRestartWindow, file.Detection.RestartWindow, "NERV_DETECTION_RESTART_WINDOW", "detection.restart_window"},
		{&cfg.NotificationDebounce, chooseString(file.Notifications.Debounce, file.Notification.Debounce), "NERV_NOTIFICATION_DEBOUNCE", "notifications.debounce"},
		{&cfg.HTTPTimeout, chooseString(file.Server.HTTPTimeout, file.HTTP.Timeout), "NERV_HTTP_TIMEOUT", "server.http_timeout"},
	} {
		if err := setDuration(item.dst, item.value, item.env, item.path); err != nil {
			return err
		}
	}
	setInt(&cfg.DetectionWorkers, file.Detection.Workers, "NERV_DETECTION_WORKERS")
	setInt(&cfg.DetectionQueueCapacity, file.Detection.QueueCapacity, "NERV_DETECTION_QUEUE_CAPACITY")
	setInt(&cfg.DetectionRestartThreshold, file.Detection.RestartThreshold, "NERV_DETECTION_RESTART_THRESHOLD")
	if file.Agent.ModelTimeout == nil && !legacySet("NERV_AGENT_MODEL_TIMEOUT") {
		cfg.AgentModelTimeout = cfg.HTTPTimeout
	}
	if file.Agent.ToolTimeout == nil && !legacySet("NERV_AGENT_TOOL_TIMEOUT") {
		cfg.AgentToolTimeout = cfg.HTTPTimeout
	}
	if file.Detection.Namespaces != nil && !legacyTrimmedSet("NERV_DETECTION_NAMESPACES") {
		cfg.DetectionNamespaces = make([]string, 0, len(*file.Detection.Namespaces))
		for _, namespace := range *file.Detection.Namespaces {
			if namespace = strings.TrimSpace(namespace); namespace != "" {
				cfg.DetectionNamespaces = append(cfg.DetectionNamespaces, namespace)
			}
		}
	}
	setString(&cfg.DetectionMaintenanceAnnotation, file.Detection.MaintenanceAnnotation, "NERV_DETECTION_MAINTENANCE_ANNOTATION")
	setString(&cfg.GotifyURL, file.Notifications.GotifyURL, "NERV_GOTIFY_URL")
	setTrimmedString(&cfg.UIURL, file.Notifications.UIURL, "NERV_UI_URL")
	if tokenEnv := valueOr(file.Notifications.GotifyTokenEnv, ""); tokenEnv != "" && !legacySet("NERV_GOTIFY_TOKEN") {
		token := os.Getenv(tokenEnv)
		if token == "" {
			return fmt.Errorf("secret reference %q is not set", tokenEnv)
		}
		cfg.GotifyToken = token
	}
	// Database URL and GitHub credentials remain secrets supplied through environment variables.
	if ref := valueOr(file.Database.URLFromEnv, ""); ref != "" && !legacySet("DATABASE_URL") {
		cfg.DatabaseURL = os.Getenv(ref)
		if cfg.DatabaseURL == "" {
			return fmt.Errorf("secret reference %q is not set", ref)
		}
	}
	setString(&cfg.OTLPEndpoint, file.Telemetry.OTLPEndpoint, "OTEL_EXPORTER_OTLP_ENDPOINT")
	setBool(&cfg.OTLPInsecure, file.Telemetry.OTLPInsecure, "OTEL_EXPORTER_OTLP_INSECURE")
	setString(&cfg.GitHubApp.BaseBranch, file.Remediation.GitHubBaseBranch, "NERV_GITHUB_BASE_BRANCH")
	setString(&cfg.GitHubApp.APIURL, file.Remediation.GitHubAPIURL, "NERV_GITHUB_API_URL")
	setString(&cfg.GitHubApp.AppID, file.Remediation.GitHubApp.AppID, "NERV_GITHUB_APP_ID")
	setString(&cfg.GitHubApp.InstallationID, file.Remediation.GitHubApp.InstallationID, "NERV_GITHUB_APP_INSTALLATION_ID")
	cfg.GitHubApp.Timeout = cfg.HTTPTimeout
	if file.MCP.Enabled != nil {
		cfg.MCPEnabled = *file.MCP.Enabled
	}
	cfg.MCPServers = mcp
	return nil
}

func loadRemediationConfig(file *configFile) (remediation.Config, error) {
	executor, repository := os.Getenv("NERV_REMEDIATION_EXECUTOR"), os.Getenv("NERV_GITOPS_REPOSITORY")
	if executor == "" && file != nil {
		executor = valueOr(file.Remediation.Executor, "")
	}
	if repository == "" && file != nil {
		repository = valueOr(file.Remediation.Repository, "")
	}
	targetsJSON := os.Getenv("NERV_REMEDIATION_TARGETS_JSON")
	if targetsJSON == "" {
		targetsJSON = os.Getenv("NERV_GITOPS_TARGETS_JSON")
	}
	if targetsJSON == "" && file != nil && file.Remediation.Targets != nil {
		targets := make([]remediation.Target, 0, len(*file.Remediation.Targets))
		for i, target := range *file.Remediation.Targets {
			if target.ID == nil || target.Resource.APIVersion == nil || target.Resource.Kind == nil || target.Resource.Namespace == nil || target.Resource.Name == nil {
				return remediation.Config{}, fmt.Errorf("remediation.targets[%d] requires id and complete resource", i)
			}
			entry := remediation.Target{ID: *target.ID, Resource: remediation.Resource{APIVersion: *target.Resource.APIVersion, Kind: *target.Resource.Kind, Namespace: *target.Resource.Namespace, Name: *target.Resource.Name}}
			if target.Path != nil {
				entry.Path = *target.Path
			}
			targets = append(targets, entry)
		}
		data, err := json.Marshal(targets)
		if err != nil {
			return remediation.Config{}, fmt.Errorf("encode remediation.targets: %w", err)
		}
		targetsJSON = string(data)
	}
	return remediation.ParseConfig(executor, repository, targetsJSON)
}

func legacySet(key string) bool        { return os.Getenv(key) != "" }
func legacyTrimmedSet(key string) bool { return strings.TrimSpace(os.Getenv(key)) != "" }
func setTrimmedString(dst *string, value *string, env string) {
	if value != nil && !legacyTrimmedSet(env) {
		*dst = strings.TrimSpace(*value)
	}
}
func chooseString(values ...*string) *string {
	for _, value := range values {
		if value != nil {
			return value
		}
	}
	return nil
}
func valueOr[T any](value *T, fallback T) T {
	if value != nil {
		return *value
	}
	return fallback
}
