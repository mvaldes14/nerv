package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"
	"github.com/mvaldes14/nerv/internal/api"
	"github.com/mvaldes14/nerv/internal/config"
	"github.com/mvaldes14/nerv/internal/detection"
	"github.com/mvaldes14/nerv/internal/githubapp"
	"github.com/mvaldes14/nerv/internal/housekeeping"
	"github.com/mvaldes14/nerv/internal/investigation"
	k8stools "github.com/mvaldes14/nerv/internal/kubernetes"
	"github.com/mvaldes14/nerv/internal/llm"
	"github.com/mvaldes14/nerv/internal/mcp"
	"github.com/mvaldes14/nerv/internal/notify"
	"github.com/mvaldes14/nerv/internal/remediation"
	"github.com/mvaldes14/nerv/internal/store"
	"github.com/mvaldes14/nerv/internal/telemetry"
)

func main() {
	if err := run(os.Args); err != nil {
		fmt.Fprintf(os.Stderr, "nerv: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) < 2 {
		usage()
		return errors.New("missing command")
	}
	configPath, commandArgs, err := extractConfigFlag(args[1:])
	if err != nil {
		return err
	}
	args = append(args[:1], commandArgs...)
	if len(args) < 2 {
		usage()
		return errors.New("missing command")
	}
	if args[1] == "version" {
		fmt.Println("nerv dev")
		return nil
	}
	if args[1] == "help" || args[1] == "-h" || args[1] == "--help" {
		usage()
		return nil
	}

	cfg, err := config.LoadFile(configPath)
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))

	shutdownTelemetry, err := telemetry.Setup(ctx, "nerv", cfg.OTLPEndpoint, cfg.OTLPInsecure)
	if err != nil {
		return err
	}
	defer shutdownTelemetry(context.Background())

	if args[1] == "retention" {
		return runRetention(ctx, args[2:], cfg, logger)
	}
	postgres, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer postgres.Close()
	svc, remediationSvc, kubeClient, cleanup, err := buildService(ctx, cfg, postgres, logger)
	if err != nil {
		return err
	}
	defer cleanup()

	switch args[1] {
	case "ask":
		return runAsk(args[2:], svc)
	case "serve":
		retention := housekeeping.Service{Policy: cfg.Retention, Store: postgres, Logger: logger}
		return runServe(ctx, args[2:], cfg, svc, remediationSvc, kubeClient, postgres, retention, logger)
	default:
		usage()
		return fmt.Errorf("unknown command %q", args[1])
	}
}

func extractConfigFlag(args []string) (string, []string, error) {
	var path string
	seen := false
	remaining := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			remaining = append(remaining, args[i:]...)
			break
		}
		switch {
		case arg == "--config":
			if seen {
				return "", nil, errors.New("--config may only be specified once")
			}
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
				return "", nil, errors.New("--config requires a file path")
			}
			i++
			path = args[i]
			seen = true
		case strings.HasPrefix(arg, "--config="):
			if seen {
				return "", nil, errors.New("--config may only be specified once")
			}
			path = strings.TrimPrefix(arg, "--config=")
			seen = true
			if path == "" {
				return "", nil, errors.New("--config requires a file path")
			}
		default:
			remaining = append(remaining, arg)
		}
	}
	return path, remaining, nil
}

func buildService(ctx context.Context, cfg config.Config, postgres *store.Postgres, logger *slog.Logger) (*investigation.Service, *remediation.Service, *k8stools.Client, func(), error) {
	dbosCtx, err := dbos.NewContext(ctx, dbos.Config{DatabaseURL: cfg.DatabaseURL, AppName: "nerv"})
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("create DBOS context: %w", err)
	}
	cleanup := func() { dbos.Shutdown(dbosCtx, 10*time.Second) }

	var provider investigation.AgentLLM
	if cfg.LLMProvider == "echo" {
		provider = llm.NewEchoProvider("echo", cfg.LLMModel)
	} else {
		client := llm.NewOpenAICompatible(cfg.LLMEndpoint, cfg.LLMToken, cfg.LLMProvider, cfg.LLMModel, cfg.AgentModelTimeout)
		client.SetFallbackModel(cfg.LLMFallbackModel)
		provider = client
	}

	var nativeTools investigation.ToolExecutor
	kubeClient, err := k8stools.New(cfg.Kubeconfig)
	if err != nil {
		logger.Warn("Kubernetes tools disabled", "error", err)
	} else {
		kubeClient.ConfigureAgentTools(cfg.AgentMaxToolOutputBytes, 1000)
		nativeTools = kubeClient
	}
	toolExecutor, err := investigation.NewToolRegistry(nativeTools, cfg.AgentMaxToolOutputBytes)
	if err != nil {
		cleanup()
		return nil, nil, nil, nil, fmt.Errorf("register investigation tools: %w", err)
	}

	toolExecutor, stopMCP := mcp.Start(ctx, cfg, toolExecutor, logger)
	cleanup = func() {
		dbos.Shutdown(dbosCtx, 10*time.Second)
		stopMCP()
	}

	var notifier investigation.Notifier
	if cfg.GotifyURL != "" || cfg.GotifyToken != "" {
		notifier = notify.NewGotify(cfg.GotifyURL, cfg.GotifyToken, cfg.UIURL, cfg.HTTPTimeout, cfg.NotificationDebounce, postgres)
	}

	svc, err := investigation.NewService(investigation.Dependencies{
		DBOS:  dbosCtx,
		LLM:   provider,
		Tools: toolExecutor,
		AgentBudget: investigation.AgentBudget{
			MaxRounds:               cfg.AgentMaxRounds,
			MaxToolCalls:            cfg.AgentMaxToolCalls,
			Timeout:                 cfg.AgentTimeout,
			MaxTokens:               cfg.AgentMaxTokens,
			FinalAnswerTokenReserve: cfg.AgentFinalAnswerReserveTokens,
			ToolConcurrency:         cfg.AgentToolConcurrency,
			ModelTimeout:            cfg.AgentModelTimeout,
			ToolTimeout:             cfg.AgentToolTimeout,
			MaxEvidenceBytes:        cfg.AgentMaxEvidenceBytes,
			MaxCostUSD:              cfg.AgentMaxCostUSD,
			InputPricePerM:          cfg.AgentInputPricePerMTokens,
			OutputPricePerM:         cfg.AgentOutputPricePerMTokens,
		},
		Store:            postgres,
		Notifier:         notifier,
		AgentProvider:    cfg.LLMProvider,
		AgentModel:       cfg.LLMModel,
		IncidentCooldown: cfg.DetectionCooldown,
		AdmissionPolicy: investigation.AdmissionPolicy{
			MaxConcurrent:     cfg.AdmissionMaxConcurrent,
			LeaseTTL:          cfg.AdmissionLeaseTTL,
			AskPerMinute:      cfg.AdmissionAskPerMinute,
			AlertPerMinute:    cfg.AdmissionAlertPerMinute,
			DetectorPerMinute: cfg.AdmissionDetectorPerMinute,
			DailyMaxTokens:    cfg.AdmissionDailyMaxTokens,
			DailyMaxCostUSD:   cfg.AdmissionDailyMaxCostUSD,
		},
	})
	if err != nil {
		cleanup()
		return nil, nil, nil, nil, err
	}
	var remediationExecutor remediation.Executor
	var repoReader remediation.RepositoryReader
	switch cfg.Remediation.Executor {
	case remediation.ExecutorGitOps:
		if cfg.GitHubApp.AppID != "" {
			githubClient, githubErr := githubapp.New(cfg.GitHubApp)
			if githubErr != nil {
				cleanup()
				return nil, nil, nil, nil, fmt.Errorf("configure GitHub App client: %w", githubErr)
			}
			repoReader = githubClient
			remediationExecutor = remediation.NewGitOpsExecutor(githubClient)
		}
	case remediation.ExecutorKubernetes:
		if kubeClient == nil {
			cleanup()
			return nil, nil, nil, nil, fmt.Errorf("configure Kubernetes remediation executor: Kubernetes client is unavailable")
		}
		remediationExecutor, err = remediation.NewKubernetesExecutor(kubeClient.Clientset(), 2*time.Minute)
		if err != nil {
			cleanup()
			return nil, nil, nil, nil, fmt.Errorf("configure Kubernetes remediation executor: %w", err)
		}
	}
	remediationSvc, err := remediation.NewService(cfg.Remediation, postgres, remediationExecutor)
	if err != nil {
		cleanup()
		return nil, nil, nil, nil, fmt.Errorf("configure remediation service: %w", err)
	}
	if kubeClient != nil && cfg.LLMProvider != "echo" {
		remediationSvc.ConfigureReview(svc, repoReader, kubeClient.Clientset())
	}
	if err := dbos.Launch(dbosCtx); err != nil {
		cleanup()
		return nil, nil, nil, nil, fmt.Errorf("launch DBOS: %w", err)
	}
	reconciled, err := postgres.ReconcileTerminalInvestigations(ctx)
	if err != nil {
		cleanup()
		return nil, nil, nil, nil, fmt.Errorf("reconcile terminal investigations: %w", err)
	}
	if reconciled.IncidentsFailed > 0 || reconciled.LeasesReleased > 0 {
		logger.Warn("reconciled terminal investigations", "incidents_failed", reconciled.IncidentsFailed, "leases_released", reconciled.LeasesReleased)
	}
	return svc, remediationSvc, kubeClient, cleanup, nil
}

func runAsk(args []string, svc *investigation.Service) error {
	fs := flag.NewFlagSet("ask", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	timeout := fs.Duration("timeout", 90*time.Second, "investigation timeout")
	namespace := fs.String("namespace", "", "Kubernetes namespace")
	kind := fs.String("kind", "", "Kubernetes resource kind")
	name := fs.String("name", "", "Kubernetes resource name")
	container := fs.String("container", "", "pod container")
	if err := fs.Parse(args); err != nil {
		return err
	}
	question := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if question == "" {
		return errors.New("ask requires a question")
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	req := investigation.Request{Question: question, Source: investigation.SourceCLI}
	if *name != "" {
		req.Target = &investigation.Target{Namespace: *namespace, Kind: *kind, Name: *name, Container: *container}
	}
	finding, err := svc.Ask(ctx, req)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(finding)
}

func runServe(ctx context.Context, args []string, cfg config.Config, svc *investigation.Service, remediationSvc *remediation.Service, kubeClient *k8stools.Client, postgres *store.Postgres, retention housekeeping.Service, logger *slog.Logger) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	addr := fs.String("addr", cfg.Addr, "listen address")
	if err := fs.Parse(args); err != nil {
		return err
	}

	detectorCtx, stopDetector := context.WithCancel(ctx)
	var detectorDone chan struct{}
	defer func() {
		stopDetector()
		if detectorDone != nil {
			<-detectorDone
		}
	}()
	if cfg.DetectionEnabled {
		if kubeClient == nil {
			logger.Warn("autonomous Kubernetes detection disabled because Kubernetes client is unavailable")
		} else {
			detector, err := detection.New(kubeClient.Clientset(), kubeClient.Dynamic(), svc, detection.Config{
				Persistence:           cfg.DetectionPersistence,
				Cooldown:              cfg.DetectionCooldown,
				Resync:                cfg.DetectionResync,
				Workers:               cfg.DetectionWorkers,
				QueueCapacity:         cfg.DetectionQueueCapacity,
				RestartThreshold:      int32(cfg.DetectionRestartThreshold),
				RestartWindow:         cfg.DetectionRestartWindow,
				Namespaces:            cfg.DetectionNamespaces,
				MaintenanceAnnotation: cfg.DetectionMaintenanceAnnotation,
				AcceptTimeout:         cfg.HTTPTimeout,
				FluxEnabled:           cfg.DetectionFluxEnabled,
				Silence:               postgres.GetDetectorSilence,
			}, logger)
			if err != nil {
				return fmt.Errorf("configure autonomous Kubernetes detection: %w", err)
			}
			detectorDone = make(chan struct{})
			go func() {
				defer close(detectorDone)
				if err := detector.Run(detectorCtx); err != nil {
					logger.Error("autonomous Kubernetes detection stopped", "error", err)
				}
			}()
		}
	}

	if cfg.Retention.Enabled && cfg.Retention.Investigations > 0 {
		retentionCtx, stopRetention := context.WithCancel(ctx)
		retentionDone := make(chan struct{})
		go func() {
			defer close(retentionDone)
			retention.Schedule(retentionCtx)
		}()
		defer func() {
			stopRetention()
			<-retentionDone
		}()
	}

	privateExportValues := []string{
		cfg.DatabaseURL, cfg.Kubeconfig, cfg.LLMEndpoint, cfg.LLMToken,
		cfg.GotifyURL, cfg.GotifyToken, cfg.UIURL, cfg.OTLPEndpoint,
		cfg.GitHubApp.APIURL, cfg.GitHubApp.PrivateKey,
	}
	for _, server := range cfg.MCPServers {
		privateExportValues = append(privateExportValues, server.URL)
		if server.TokenEnv != "" {
			privateExportValues = append(privateExportValues, os.Getenv(server.TokenEnv))
		}
	}
	for _, key := range []string{"OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_TRACES_HEADERS", "OTEL_EXPORTER_OTLP_METRICS_HEADERS"} {
		for _, entry := range strings.Split(os.Getenv(key), ",") {
			if _, value, ok := strings.Cut(entry, "="); ok {
				privateExportValues = append(privateExportValues, value)
				if decoded, err := url.PathUnescape(value); err == nil {
					privateExportValues = append(privateExportValues, decoded)
				}
			}
		}
	}
	handler := api.NewHandler(api.Dependencies{
		Service: svc, Remediation: remediationSvc, Notes: postgres, DetectorSilence: postgres,
		Dashboard: svc.DashboardUsage, DashboardSettings: cfg.OperationalSettings(),
		AuthToken: cfg.AuthToken, ExportPrivateValues: privateExportValues,
		AskTimeout: cfg.AgentTimeout + 15*time.Second, Logger: logger,
	})
	srv := &http.Server{Addr: *addr, Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	errCh := make(chan error, 1)
	go func() {
		logger.Info("NERV listening", "addr", *addr)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `Usage:
  nerv [--config /etc/nerv/config.yaml] ask [--timeout 90s] [--namespace ns --kind pod --name pod] <question>
  nerv [--config /etc/nerv/config.yaml] serve [--addr 127.0.0.1:8080]
  nerv [--config /etc/nerv/config.yaml] retention status
  nerv [--config /etc/nerv/config.yaml] retention run [--dry-run]
  nerv [--config /etc/nerv/config.yaml] version
`)
}
