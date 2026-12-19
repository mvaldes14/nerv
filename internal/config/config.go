package config

import (
	"fmt"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/mvaldes14/nerv/internal/githubapp"
	"github.com/mvaldes14/nerv/internal/remediation"
)

// Config contains process-level settings. Secrets come from environment
// variables locally and Vault/ESO in cluster deployments.
type Config struct {
	Addr                           string
	AuthToken                      string
	DatabaseURL                    string
	Kubeconfig                     string
	LLMProvider                    string
	LLMModel                       string
	LLMFallbackModel               string
	LLMEndpoint                    string
	LLMToken                       string
	GotifyURL                      string
	GotifyToken                    string
	UIURL                          string
	NotificationDebounce           time.Duration
	HTTPTimeout                    time.Duration
	AgentMaxRounds                 int
	AgentMaxToolCalls              int
	AgentTimeout                   time.Duration
	AgentMaxTokens                 int
	AgentFinalAnswerReserveTokens  int
	AgentToolConcurrency           int
	AgentModelTimeout              time.Duration
	AgentToolTimeout               time.Duration
	AgentMaxEvidenceBytes          int
	AgentMaxToolOutputBytes        int
	AgentMaxCostUSD                float64
	AgentInputPricePerMTokens      float64
	AgentOutputPricePerMTokens     float64
	AdmissionMaxConcurrent         int
	AdmissionLeaseTTL              time.Duration
	AdmissionAskPerMinute          int
	AdmissionAlertPerMinute        int
	AdmissionDetectorPerMinute     int
	AdmissionDailyMaxTokens        int
	AdmissionDailyMaxCostUSD       float64
	DetectionEnabled               bool
	DetectionFluxEnabled           bool
	DetectionPersistence           time.Duration
	DetectionCooldown              time.Duration
	DetectionResync                time.Duration
	DetectionWorkers               int
	DetectionQueueCapacity         int
	DetectionRestartThreshold      int
	DetectionRestartWindow         time.Duration
	DetectionNamespaces            []string
	DetectionMaintenanceAnnotation string
	OTLPEndpoint                   string
	OTLPInsecure                   bool
	Retention                      Retention
	Remediation                    remediation.Config
	GitHubApp                      githubapp.Config
	MCPEnabled                     bool
	MCPServers                     map[string]MCPServer
}

func Load() (Config, error) {
	return LoadFile(strings.TrimSpace(os.Getenv(configFileEnv)))
}

// LoadFile loads configuration from path, falling back to the legacy environment
// configuration when path is empty.
func LoadFile(path string) (Config, error) {
	if strings.TrimSpace(path) == "" {
		path = strings.TrimSpace(os.Getenv(configFileEnv))
	}
	file, mcpServers, err := readConfigFile(path)
	if err != nil {
		return Config{}, err
	}

	httpTimeout, err := durationOr("NERV_HTTP_TIMEOUT", 30*time.Second)
	if err != nil {
		return Config{}, err
	}
	cfg := Config{
		Addr:                           envOr("NERV_ADDR", "127.0.0.1:8080"),
		AuthToken:                      os.Getenv("NERV_AUTH_TOKEN"),
		DatabaseURL:                    os.Getenv("DATABASE_URL"),
		Kubeconfig:                     os.Getenv("KUBECONFIG"),
		LLMProvider:                    envOr("NERV_LLM_PROVIDER", "agentgateway"),
		LLMModel:                       envOr("NERV_LLM_MODEL", "openai/gpt-5-mini"),
		LLMFallbackModel:               strings.TrimSpace(os.Getenv("NERV_LLM_FALLBACK_MODEL")),
		LLMEndpoint:                    envOr("NERV_LLM_ENDPOINT", os.Getenv("NERV_AGENTGATEWAY_URL")),
		LLMToken:                       envOr("NERV_LLM_TOKEN", os.Getenv("NERV_AGENTGATEWAY_TOKEN")),
		GotifyURL:                      os.Getenv("NERV_GOTIFY_URL"),
		GotifyToken:                    os.Getenv("NERV_GOTIFY_TOKEN"),
		UIURL:                          strings.TrimSpace(os.Getenv("NERV_UI_URL")),
		HTTPTimeout:                    httpTimeout,
		DetectionNamespaces:            listOr("NERV_DETECTION_NAMESPACES", nil),
		DetectionMaintenanceAnnotation: envOr("NERV_DETECTION_MAINTENANCE_ANNOTATION", "nerv.io/maintenance"),
		OTLPEndpoint:                   os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"),
	}
	if cfg.NotificationDebounce, err = durationOr("NERV_NOTIFICATION_DEBOUNCE", 2*time.Minute); err != nil {
		return Config{}, err
	}
	if cfg.AgentMaxRounds, err = intOr("NERV_AGENT_MAX_ROUNDS", 4); err != nil {
		return Config{}, err
	}
	if cfg.AgentMaxToolCalls, err = intOr("NERV_AGENT_MAX_TOOL_CALLS", 6); err != nil {
		return Config{}, err
	}
	if cfg.AgentTimeout, err = durationOr("NERV_AGENT_TIMEOUT", 75*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.AgentMaxTokens, err = intOr("NERV_AGENT_MAX_TOKENS", 12000); err != nil {
		return Config{}, err
	}
	if cfg.AgentFinalAnswerReserveTokens, err = nonNegativeIntOr("NERV_AGENT_FINAL_ANSWER_RESERVE_TOKENS", 2048); err != nil {
		return Config{}, err
	}
	if cfg.AgentToolConcurrency, err = intOr("NERV_AGENT_TOOL_CONCURRENCY", 2); err != nil {
		return Config{}, err
	}
	if cfg.AgentModelTimeout, err = durationOr("NERV_AGENT_MODEL_TIMEOUT", httpTimeout); err != nil {
		return Config{}, err
	}
	if cfg.AgentToolTimeout, err = durationOr("NERV_AGENT_TOOL_TIMEOUT", httpTimeout); err != nil {
		return Config{}, err
	}
	if cfg.AgentMaxEvidenceBytes, err = intOr("NERV_AGENT_MAX_EVIDENCE_BYTES", 32*1024); err != nil {
		return Config{}, err
	}
	if cfg.AgentMaxToolOutputBytes, err = intOr("NERV_AGENT_MAX_TOOL_OUTPUT_BYTES", 32*1024); err != nil {
		return Config{}, err
	}
	if cfg.AgentMaxCostUSD, err = floatOr("NERV_AGENT_MAX_COST_USD", 0); err != nil {
		return Config{}, err
	}
	if cfg.AgentInputPricePerMTokens, err = floatOr("NERV_AGENT_INPUT_PRICE_PER_MILLION_TOKENS_USD", 0); err != nil {
		return Config{}, err
	}
	if cfg.AgentOutputPricePerMTokens, err = floatOr("NERV_AGENT_OUTPUT_PRICE_PER_MILLION_TOKENS_USD", 0); err != nil {
		return Config{}, err
	}
	if cfg.AdmissionMaxConcurrent, err = intOr("NERV_ADMISSION_MAX_CONCURRENT", 2); err != nil {
		return Config{}, err
	}
	if cfg.AdmissionLeaseTTL, err = durationOr("NERV_ADMISSION_LEASE_TTL", 10*time.Minute); err != nil {
		return Config{}, err
	}
	if cfg.AdmissionAskPerMinute, err = intOr("NERV_ADMISSION_ASK_PER_MINUTE", 6); err != nil {
		return Config{}, err
	}
	if cfg.AdmissionAlertPerMinute, err = intOr("NERV_ADMISSION_ALERT_PER_MINUTE", 30); err != nil {
		return Config{}, err
	}
	if cfg.AdmissionDetectorPerMinute, err = intOr("NERV_ADMISSION_DETECTOR_PER_MINUTE", 30); err != nil {
		return Config{}, err
	}
	if cfg.AdmissionDailyMaxTokens, err = intOr("NERV_ADMISSION_DAILY_MAX_TOKENS", 240000); err != nil {
		return Config{}, err
	}
	if cfg.AdmissionDailyMaxCostUSD, err = floatOr("NERV_ADMISSION_DAILY_MAX_COST_USD", 0); err != nil {
		return Config{}, err
	}
	if cfg.DetectionEnabled, err = boolOr("NERV_DETECTION_ENABLED", false); err != nil {
		return Config{}, err
	}
	if cfg.DetectionFluxEnabled, err = boolOr("NERV_DETECTION_FLUX_ENABLED", false); err != nil {
		return Config{}, err
	}
	if cfg.DetectionPersistence, err = durationOr("NERV_DETECTION_PERSISTENCE", 2*time.Minute); err != nil {
		return Config{}, err
	}
	if cfg.DetectionCooldown, err = durationOr("NERV_DETECTION_COOLDOWN", 30*time.Minute); err != nil {
		return Config{}, err
	}
	if cfg.DetectionResync, err = durationOr("NERV_DETECTION_RESYNC", 30*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.DetectionWorkers, err = intOr("NERV_DETECTION_WORKERS", 2); err != nil {
		return Config{}, err
	}
	if cfg.DetectionQueueCapacity, err = intOr("NERV_DETECTION_QUEUE_CAPACITY", 512); err != nil {
		return Config{}, err
	}
	if cfg.DetectionRestartThreshold, err = intOr("NERV_DETECTION_RESTART_THRESHOLD", 3); err != nil {
		return Config{}, err
	}
	if cfg.DetectionRestartWindow, err = durationOr("NERV_DETECTION_RESTART_WINDOW", 10*time.Minute); err != nil {
		return Config{}, err
	}
	if cfg.OTLPInsecure, err = boolOr("OTEL_EXPORTER_OTLP_INSECURE", true); err != nil {
		return Config{}, err
	}
	if cfg.Retention, err = loadRetention(file); err != nil {
		return Config{}, err
	}
	if cfg.Remediation, err = loadRemediationConfig(file); err != nil {
		return Config{}, err
	}
	cfg.GitHubApp = githubapp.Config{
		AppID:          os.Getenv("NERV_GITHUB_APP_ID"),
		InstallationID: os.Getenv("NERV_GITHUB_APP_INSTALLATION_ID"),
		PrivateKey:     os.Getenv("NERV_GITHUB_APP_PRIVATE_KEY"),
		BaseBranch:     envOr("NERV_GITHUB_BASE_BRANCH", "main"),
		APIURL:         envOr("NERV_GITHUB_API_URL", "https://api.github.com"),
		Timeout:        httpTimeout,
	}
	if err := applyConfigFile(&cfg, file, mcpServers); err != nil {
		return Config{}, err
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c Config) Validate() error {
	if err := c.Retention.Validate(); err != nil {
		return err
	}
	if c.UIURL != "" {
		parsed, err := url.Parse(c.UIURL)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return fmt.Errorf("NERV_UI_URL must be an absolute HTTP(S) URL without credentials, query, or fragment")
		}
	}
	if err := c.Remediation.Validate(); err != nil {
		return err
	}
	githubValues := 0
	for _, value := range []string{c.GitHubApp.AppID, c.GitHubApp.InstallationID, c.GitHubApp.PrivateKey} {
		if strings.TrimSpace(value) != "" {
			githubValues++
		}
	}
	if githubValues != 0 && githubValues != 3 {
		return fmt.Errorf("NERV_GITHUB_APP_ID, NERV_GITHUB_APP_INSTALLATION_ID, and NERV_GITHUB_APP_PRIVATE_KEY must be configured together")
	}
	if githubValues == 3 && c.Remediation.Executor != remediation.ExecutorGitOps {
		return fmt.Errorf("GitHub App submission requires gitops remediation executor")
	}
	if c.HTTPTimeout <= 0 || c.AgentTimeout <= 0 || c.AgentModelTimeout <= 0 || c.AgentToolTimeout <= 0 {
		return fmt.Errorf("HTTP and agent timeouts must be positive")
	}
	if c.HTTPTimeout > 5*time.Minute || c.AgentTimeout > 15*time.Minute || c.AgentModelTimeout > 5*time.Minute || c.AgentToolTimeout > 5*time.Minute {
		return fmt.Errorf("HTTP and agent timeouts exceed safety caps")
	}
	if c.NotificationDebounce <= 0 || c.NotificationDebounce > 15*time.Minute {
		return fmt.Errorf("NERV_NOTIFICATION_DEBOUNCE must be positive and at most 15m")
	}
	if c.LLMFallbackModel != "" && c.LLMFallbackModel == c.LLMModel {
		return fmt.Errorf("NERV_LLM_FALLBACK_MODEL must differ from NERV_LLM_MODEL")
	}
	if c.AgentMaxRounds < 1 || c.AgentMaxRounds > 20 {
		return fmt.Errorf("NERV_AGENT_MAX_ROUNDS must be between 1 and 20")
	}
	if c.AgentMaxToolCalls < 1 || c.AgentMaxToolCalls > 50 {
		return fmt.Errorf("NERV_AGENT_MAX_TOOL_CALLS must be between 1 and 50")
	}
	if c.AgentToolConcurrency < 1 || c.AgentToolConcurrency > 16 || c.AgentToolConcurrency > c.AgentMaxToolCalls {
		return fmt.Errorf("NERV_AGENT_TOOL_CONCURRENCY must be positive, at most 16, and no greater than tool-call budget")
	}
	if c.AgentMaxTokens < 1 || c.AgentMaxTokens > 1_000_000 {
		return fmt.Errorf("NERV_AGENT_MAX_TOKENS must be between 1 and 1000000")
	}
	if c.AgentFinalAnswerReserveTokens < 0 || c.AgentFinalAnswerReserveTokens >= c.AgentMaxTokens {
		return fmt.Errorf("NERV_AGENT_FINAL_ANSWER_RESERVE_TOKENS must be non-negative and lower than NERV_AGENT_MAX_TOKENS")
	}
	if c.AgentMaxEvidenceBytes < 256 || c.AgentMaxEvidenceBytes > 1<<20 || c.AgentMaxToolOutputBytes < 256 || c.AgentMaxToolOutputBytes > 1<<20 {
		return fmt.Errorf("agent evidence and tool-output byte limits must be between 256 and 1048576")
	}
	for _, value := range []float64{c.AgentMaxCostUSD, c.AgentInputPricePerMTokens, c.AgentOutputPricePerMTokens, c.AdmissionDailyMaxCostUSD} {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return fmt.Errorf("agent and admission cost values must be finite numbers")
		}
	}
	if c.AgentMaxCostUSD < 0 || c.AgentInputPricePerMTokens < 0 || c.AgentOutputPricePerMTokens < 0 {
		return fmt.Errorf("agent cost and price values cannot be negative")
	}
	if c.AgentMaxCostUSD > 10_000 || c.AgentInputPricePerMTokens > 1_000_000 || c.AgentOutputPricePerMTokens > 1_000_000 {
		return fmt.Errorf("agent cost and price values exceed safety caps")
	}
	pricingSet := c.AgentInputPricePerMTokens > 0 && c.AgentOutputPricePerMTokens > 0
	pricingPartial := (c.AgentInputPricePerMTokens > 0) != (c.AgentOutputPricePerMTokens > 0)
	if pricingPartial {
		return fmt.Errorf("both agent input and output prices must be configured together")
	}
	if c.AgentMaxCostUSD > 0 && !pricingSet {
		return fmt.Errorf("agent cost ceiling requires input and output price configuration")
	}
	if c.AdmissionMaxConcurrent < 1 || c.AdmissionMaxConcurrent > 64 {
		return fmt.Errorf("NERV_ADMISSION_MAX_CONCURRENT must be between 1 and 64")
	}
	if c.AdmissionLeaseTTL < c.AgentTimeout || c.AdmissionLeaseTTL > time.Hour {
		return fmt.Errorf("NERV_ADMISSION_LEASE_TTL must be at least the agent timeout and at most 1h")
	}
	if c.AdmissionAskPerMinute < 1 || c.AdmissionAlertPerMinute < 1 || c.AdmissionDetectorPerMinute < 1 || c.AdmissionAskPerMinute > 1000 || c.AdmissionAlertPerMinute > 10000 || c.AdmissionDetectorPerMinute > 10000 {
		return fmt.Errorf("admission per-minute limits exceed safety caps")
	}
	if c.AdmissionDailyMaxTokens < 1 || c.AdmissionDailyMaxTokens > 100_000_000 {
		return fmt.Errorf("NERV_ADMISSION_DAILY_MAX_TOKENS exceeds safety cap")
	}
	if c.AdmissionDailyMaxCostUSD < 0 || c.AdmissionDailyMaxCostUSD > 10_000 {
		return fmt.Errorf("NERV_ADMISSION_DAILY_MAX_COST_USD exceeds safety cap")
	}
	if c.DetectionWorkers < 1 || c.DetectionQueueCapacity < 1 || c.DetectionRestartThreshold < 1 {
		return fmt.Errorf("detection workers, queue capacity, and restart threshold must be positive")
	}
	if c.DetectionPersistence <= 0 || c.DetectionCooldown <= 0 || c.DetectionResync <= 0 || c.DetectionRestartWindow <= 0 {
		return fmt.Errorf("detection durations must be positive")
	}
	if c.AdmissionDailyMaxCostUSD > 0 && !pricingSet {
		return fmt.Errorf("daily cost ceiling requires input and output price configuration")
	}
	return nil
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func durationOr(key string, fallback time.Duration) (time.Duration, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration", key)
	}
	return parsed, nil
}

func intOr(key string, fallback int) (int, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed < 1 {
		return 0, fmt.Errorf("%s must be a positive integer", key)
	}
	return parsed, nil
}

func nonNegativeIntOr(key string, fallback int) (int, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed < 0 {
		return 0, fmt.Errorf("%s must be a non-negative integer", key)
	}
	return parsed, nil
}

func floatOr(key string, fallback float64) (float64, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil || parsed < 0 || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		return 0, fmt.Errorf("%s must be a non-negative number", key)
	}
	return parsed, nil
}

func listOr(key string, fallback []string) []string {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	var result []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			result = append(result, item)
		}
	}
	return result
}

func boolOr(key string, fallback bool) (bool, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%s must be true or false", key)
	}
	return parsed, nil
}
