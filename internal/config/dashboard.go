package config

// OperationalSetting is an explicitly allowlisted, read-only effective setting.
// URLs are represented by configured booleans; credentials are never included.
type OperationalSetting struct {
	Group string `json:"group"`
	Key   string `json:"key"`
	Value any    `json:"value"`
}

func (c Config) OperationalSettings() []OperationalSetting {
	settings := []OperationalSetting{}
	add := func(group, key string, value any) {
		settings = append(settings, OperationalSetting{Group: group, Key: key, Value: value})
	}
	add("Model and routing", "NERV_LLM_PROVIDER", c.LLMProvider)
	add("Model and routing", "NERV_LLM_MODEL", c.LLMModel)
	add("Model and routing", "NERV_LLM_FALLBACK_MODEL", c.LLMFallbackModel)
	add("Model and routing", "NERV_AGENTGATEWAY_URL", c.AgentgatewayURL != "")
	add("Model and routing", "NERV_DECISION_GATEWAY_URL", c.DecisionGatewayURL != "")
	add("Model and routing", "NERV_DECISION_NAME", c.DecisionName)
	add("Model and routing", "NERV_DECISION_VERSION", c.DecisionVersion)
	add("Model and routing", "NERV_QUALITY_DECISION_NAME", c.QualityDecisionName)
	add("Model and routing", "NERV_QUALITY_DECISION_VERSION", c.QualityDecisionVersion)
	add("Investigation budgets", "NERV_AGENT_MAX_ROUNDS", c.AgentMaxRounds)
	add("Investigation budgets", "NERV_AGENT_MAX_TOOL_CALLS", c.AgentMaxToolCalls)
	add("Investigation budgets", "NERV_AGENT_MAX_TOKENS", c.AgentMaxTokens)
	add("Investigation budgets", "NERV_AGENT_FINAL_ANSWER_RESERVE_TOKENS", c.AgentFinalAnswerReserveTokens)
	add("Investigation budgets", "NERV_AGENT_TIMEOUT", c.AgentTimeout.String())
	add("Investigation budgets", "NERV_AGENT_TOOL_CONCURRENCY", c.AgentToolConcurrency)
	add("Investigation budgets", "NERV_AGENT_MODEL_TIMEOUT", c.AgentModelTimeout.String())
	add("Investigation budgets", "NERV_AGENT_TOOL_TIMEOUT", c.AgentToolTimeout.String())
	add("Investigation budgets", "NERV_AGENT_MAX_EVIDENCE_BYTES", c.AgentMaxEvidenceBytes)
	add("Investigation budgets", "NERV_AGENT_MAX_TOOL_OUTPUT_BYTES", c.AgentMaxToolOutputBytes)
	add("Investigation budgets", "NERV_AGENT_MAX_COST_USD", c.AgentMaxCostUSD)
	add("Investigation budgets", "NERV_AGENT_INPUT_PRICE_PER_MILLION_TOKENS_USD", c.AgentInputPricePerMTokens)
	add("Investigation budgets", "NERV_AGENT_OUTPUT_PRICE_PER_MILLION_TOKENS_USD", c.AgentOutputPricePerMTokens)
	add("Admission and daily limits", "NERV_ADMISSION_MAX_CONCURRENT", c.AdmissionMaxConcurrent)
	add("Admission and daily limits", "NERV_ADMISSION_LEASE_TTL", c.AdmissionLeaseTTL.String())
	add("Admission and daily limits", "NERV_ADMISSION_ASK_PER_MINUTE", c.AdmissionAskPerMinute)
	add("Admission and daily limits", "NERV_ADMISSION_ALERT_PER_MINUTE", c.AdmissionAlertPerMinute)
	add("Admission and daily limits", "NERV_ADMISSION_DETECTOR_PER_MINUTE", c.AdmissionDetectorPerMinute)
	add("Admission and daily limits", "NERV_ADMISSION_DAILY_MAX_TOKENS", c.AdmissionDailyMaxTokens)
	add("Admission and daily limits", "NERV_ADMISSION_DAILY_MAX_COST_USD", c.AdmissionDailyMaxCostUSD)
	add("Autonomous detection", "NERV_DETECTION_ENABLED", c.DetectionEnabled)
	add("Autonomous detection", "NERV_DETECTION_FLUX_ENABLED", c.DetectionFluxEnabled)
	add("Autonomous detection", "NERV_DETECTION_PERSISTENCE", c.DetectionPersistence.String())
	add("Autonomous detection", "NERV_DETECTION_COOLDOWN", c.DetectionCooldown.String())
	add("Autonomous detection", "NERV_DETECTION_RESYNC", c.DetectionResync.String())
	add("Autonomous detection", "NERV_DETECTION_WORKERS", c.DetectionWorkers)
	add("Autonomous detection", "NERV_DETECTION_QUEUE_CAPACITY", c.DetectionQueueCapacity)
	add("Autonomous detection", "NERV_DETECTION_RESTART_THRESHOLD", c.DetectionRestartThreshold)
	add("Autonomous detection", "NERV_DETECTION_RESTART_WINDOW", c.DetectionRestartWindow.String())
	add("Autonomous detection", "NERV_DETECTION_NAMESPACES", c.DetectionNamespaces)
	add("Autonomous detection", "NERV_DETECTION_MAINTENANCE_ANNOTATION", c.DetectionMaintenanceAnnotation)
	add("Notifications and telemetry", "NERV_GOTIFY_URL", c.GotifyURL != "")
	add("Notifications and telemetry", "NERV_NOTIFICATION_DEBOUNCE", c.NotificationDebounce.String())
	add("Notifications and telemetry", "NERV_HTTP_TIMEOUT", c.HTTPTimeout.String())
	add("Notifications and telemetry", "OTEL_EXPORTER_OTLP_ENDPOINT", c.OTLPEndpoint != "")
	add("Notifications and telemetry", "OTEL_EXPORTER_OTLP_INSECURE", c.OTLPInsecure)
	return settings
}
