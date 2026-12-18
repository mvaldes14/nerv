package config

// OperationalSetting is an explicitly allowlisted, read-only effective setting.
// Keys use YAML property paths. Secret-bearing URLs and values are redacted.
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
	add("config", "version", 1)
	add("server", "server.addr", c.Addr)
	add("server", "server.http_timeout", c.HTTPTimeout.String())
	add("database", "database.url_env", c.DatabaseURL != "")
	add("database", "database.kubeconfig", c.Kubeconfig != "")
	add("llm", "llm.provider", c.LLMProvider)
	add("llm", "llm.endpoint", c.AgentgatewayURL != "")
	add("llm", "llm.model", c.LLMModel)
	add("llm", "llm.fallback_model", c.LLMFallbackModel)
	add("llm", "llm.auth.token_env", c.AgentgatewayToken != "")
	add("agent", "agent.max_rounds", c.AgentMaxRounds)
	add("agent", "agent.max_tool_calls", c.AgentMaxToolCalls)
	add("agent", "agent.max_tokens", c.AgentMaxTokens)
	add("agent", "agent.final_answer_reserve_tokens", c.AgentFinalAnswerReserveTokens)
	add("agent", "agent.timeout", c.AgentTimeout.String())
	add("agent", "agent.tool_concurrency", c.AgentToolConcurrency)
	add("agent", "agent.model_timeout", c.AgentModelTimeout.String())
	add("agent", "agent.tool_timeout", c.AgentToolTimeout.String())
	add("agent", "agent.max_evidence_bytes", c.AgentMaxEvidenceBytes)
	add("agent", "agent.max_tool_output_bytes", c.AgentMaxToolOutputBytes)
	add("agent", "agent.max_cost_usd", c.AgentMaxCostUSD)
	add("agent", "agent.input_price_per_million_tokens_usd", c.AgentInputPricePerMTokens)
	add("agent", "agent.output_price_per_million_tokens_usd", c.AgentOutputPricePerMTokens)
	add("admission", "admission.max_concurrent", c.AdmissionMaxConcurrent)
	add("admission", "admission.lease_ttl", c.AdmissionLeaseTTL.String())
	add("admission", "admission.ask_per_minute", c.AdmissionAskPerMinute)
	add("admission", "admission.alert_per_minute", c.AdmissionAlertPerMinute)
	add("admission", "admission.detector_per_minute", c.AdmissionDetectorPerMinute)
	add("admission", "admission.daily_max_tokens", c.AdmissionDailyMaxTokens)
	add("admission", "admission.daily_max_cost_usd", c.AdmissionDailyMaxCostUSD)
	retention := c.Retention.Settings()
	add("retention", "retention.enabled", retention.Enabled)
	add("retention", "retention.interval", retention.Interval)
	add("retention", "retention.investigations", retention.Investigations)
	add("retention", "retention.batch_size", retention.BatchSize)
	add("detection", "detection.enabled", c.DetectionEnabled)
	add("detection", "detection.flux_enabled", c.DetectionFluxEnabled)
	add("detection", "detection.persistence", c.DetectionPersistence.String())
	add("detection", "detection.cooldown", c.DetectionCooldown.String())
	add("detection", "detection.resync", c.DetectionResync.String())
	add("detection", "detection.workers", c.DetectionWorkers)
	add("detection", "detection.queue_capacity", c.DetectionQueueCapacity)
	add("detection", "detection.restart_threshold", c.DetectionRestartThreshold)
	add("detection", "detection.restart_window", c.DetectionRestartWindow.String())
	add("detection", "detection.namespaces", c.DetectionNamespaces)
	add("detection", "detection.maintenance_annotation", c.DetectionMaintenanceAnnotation)
	add("notifications", "notifications.gotify_url", c.GotifyURL != "")
	add("notifications", "notifications.gotify_token_env", c.GotifyToken != "")
	add("notifications", "notifications.ui_url", c.UIURL != "")
	add("notifications", "notifications.debounce", c.NotificationDebounce.String())
	add("remediation", "remediation.executor", c.Remediation.Executor)
	add("remediation", "remediation.repository", c.Remediation.Repository != "")
	add("remediation", "remediation.targets", len(c.Remediation.Targets))
	add("remediation", "remediation.github_base_branch", c.GitHubApp.BaseBranch)
	add("remediation", "remediation.github_api_url", c.GitHubApp.APIURL != "")
	add("remediation", "remediation.github_app.app_id", c.GitHubApp.AppID != "")
	add("remediation", "remediation.github_app.installation_id", c.GitHubApp.InstallationID != "")
	add("remediation", "remediation.github_app.private_key_env", c.GitHubApp.PrivateKey != "")
	add("telemetry", "telemetry.otlp_endpoint", c.OTLPEndpoint != "")
	add("telemetry", "telemetry.otlp_insecure", c.OTLPInsecure)
	add("mcp", "mcp.enabled", c.MCPEnabled)
	for name, server := range c.MCPServers {
		prefix := "mcp.servers." + name
		add("mcp", prefix+".transport", server.Transport)
		add("mcp", prefix+".insecure", server.AllowInsecureHTTP)
		add("mcp", prefix+".revision", server.Revision)
		add("mcp", prefix+".url", server.URL != "")
		add("mcp", prefix+".auth.token_env", server.TokenEnv != "")
		add("mcp", prefix+".tools.allow", append([]string(nil), server.AllowedTools...))
		add("mcp", prefix+".timeout_seconds", server.TimeoutSeconds)
		add("mcp", prefix+".max_output_bytes", server.MaxOutputBytes)
	}
	return settings
}
