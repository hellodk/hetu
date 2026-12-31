// Package main implements the K8s Cluster Intelligence Engine analyzer.
// It processes telemetry data and generates AI-powered insights.
package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"text/template"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog/log"

	ucconfig "github.com/hellodk/hetu/pkg/config"
	llmclient "github.com/hellodk/hetu/pkg/llm"
	"github.com/hellodk/hetu/pkg/logger"
	mw "github.com/hellodk/hetu/pkg/middleware"
	types "github.com/hellodk/hetu/pkg/types"

	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// version is injected at build time via -ldflags "-X main.version=…" from
// the repo VERSION file (see Dockerfile ARG VERSION / scripts/ci). It is
// reported on /api/v1/health and /api/v1/status so the UI never hardcodes it.
var version = "dev"

// Config holds analyzer configuration
type Config struct {
	ClusterID        string        `json:"clusterId"`
	CollectorURL     string        `json:"collectorUrl"`
	BindAddress      string        `json:"bindAddress"`
	LLMBackend       string        `json:"llmBackend"`
	LLMEndpoint      string        `json:"llmEndpoint"`
	LLMModel         string        `json:"llmModel"`
	LLMAPIKey        string        `json:"-"`
	AnalysisInterval time.Duration `json:"analysisInterval"`
	MetricsPort      int           `json:"metricsPort"`
	APIPort          int           `json:"apiPort"`
	MaxTokens        int           `json:"maxTokens"`
	Temperature      float64       `json:"temperature"`
	DailyTokenBudget int           `json:"dailyTokenBudget"`
}

// Analyzer is the main analyzer service
type Analyzer struct {
	config          Config
	configMu        sync.RWMutex
	unifiedDiagMu   sync.RWMutex
	unifiedCfg      ucconfig.Config
	unifiedDiag     ucconfig.Diagnostics
	configStore     ConfigStore
	httpClient      *http.Client
	latestReport    *types.ClusterHealthReport
	previousReport  *types.ClusterHealthReport
	reportHistory   []*types.ClusterHealthReport
	reportMu        sync.RWMutex
	stopCh          chan struct{}
	wg              sync.WaitGroup
	promptTemplates map[string]*template.Template

	// ready flips monotonically true once the first report has been
	// published (live analysis or mock generation). /readyz gates on it so
	// a starting pod stays out of Service endpoints until it can serve
	// data; a later degraded cycle does NOT flip it back — the process
	// still serves its API meaningfully then.
	ready atomic.Bool

	// analysisRunning prevents overlapping scheduled/manual analysis cycles.
	analysisRunning atomic.Bool

	// Daily LLM token budget accounting (SRE-09).
	dailyTokensMu   sync.Mutex
	dailyTokensUsed int64
	dailyTokensDay  string

	// Profile state: "live" or "mock". Controlled at startup via PROFILE env
	// var and at runtime via POST /api/v1/profile. The default is "live" —
	// no mock/fabricated data is served unless the operator explicitly
	// switches the profile.
	profileMu sync.RWMutex
	profile   string

	// Mock data source used only when profile == "mock". Runs on its own
	// goroutine and writes reports through broadcastReport().
	mockSource *mockSource

	// Diagnostics for the live path. Each field is updated by runAnalysis
	// and surfaced via GET /api/v1/status and the Status block on reports.
	diagMu             sync.RWMutex
	lastAnalysisAt     *time.Time
	lastAnalysisError  string
	collectorReachable bool
	collectorLastOKAt  *time.Time
	collectorLastError string
	llmReachable       bool
	llmLastOKAt        *time.Time
	llmLastError       string

	// SSE Support
	subscribers map[chan *types.ClusterHealthReport]struct{}
	subMu       sync.RWMutex

	// Workload browser (v7 Phase 1)
	workloadHandler *WorkloadHandler

	// Error aggregator (v7 Phase 3)
	errorAggregator *ErrorAggregator

	// LB log aggregator (v7 Phase 4)
	lbLogAggregator *LBLogAggregator

	// Correlator + RCA (v7 Phase 5)
	correlator *Correlator
	rcaEngine  *RCAEngine

	// Optimizer registry (v7 Phase 6)
	optimizerRegistry *OptimizerRegistry

	// Anomaly detection (v7 Phase 7)
	anomalyDetector *AnomalyDetector

	// Security scanner (v7 Phase 8)
	securityScanner *SecurityScanner

	// Pod health (v7 Phase 10)
	podHealthScanner *PodHealthScanner

	// Ingress scanner
	ingressScanner *IngressScanner

	// LLM config API
	llmConfigAPI *LLMConfigAPI

	// Initial guided setup wizard (Jenkins token + Zabbix stepper)
	setupAPI *SetupAPI

	// Embedding config API + RAG chat engine (AI Chat)
	embedConfigAPI *EmbeddingConfigAPI
	kbStore        *KBStore
	chatEngine     *ChatEngine
	agentHarness   *AgentHarness
	pgPersister    *PGPersister
	chAnalytics    *ClickHouseAnalytics
	awsNetwork     *AWSNetworkAnalyzer
	multiCluster   *MultiClusterRegistry
	alertDispatch  *AlertDispatcher
	awsCorrelation *AWSCorrelationService

	// Prometheus metrics (custom registry)
	registry         *prometheus.Registry
	analysisRuns     prometheus.Counter
	analysisErrors   prometheus.Counter
	analysisDuration prometheus.Histogram
	llmTokensUsed    prometheus.Counter
	healthScore      *prometheus.GaugeVec

	// cluster-intel gauges exporting hetu's own computed scan data.
	// Registered on a.registry via initIntelMetrics(); see intel_metrics.go.
	podHealthGauge   *prometheus.GaugeVec // cluster_intel_pod_health_total{category}
	vulnGauge        *prometheus.GaugeVec // cluster_intel_vulnerabilities_total{severity}
	cisChecksGauge   *prometheus.GaugeVec // cluster_intel_cis_checks_total{status}
	resourceCatGauge *prometheus.GaugeVec // cluster_intel_resources_category_total{category}

	// Cached per-dimension ScoreResult from the most recent analysis
	// cycle. Protected by reportMu. Used by the drill-down endpoints to
	// return the same data that produced the currently displayed
	// scores, including the untruncated AllResources lists.
	lastReliability  ScoreResult
	lastSecurity     ScoreResult
	lastCost         ScoreResult
	lastArchitecture ScoreResult

	// HTTP servers for graceful shutdown
	metricsServer *http.Server
	apiServer     *http.Server
}

// NewAnalyzer creates a new analyzer instance
func NewAnalyzer(config Config) (*Analyzer, error) {
	analyzer := &Analyzer{
		config: config,
		httpClient: &http.Client{
			Timeout: 5 * time.Minute,
		},
		stopCh:          make(chan struct{}),
		promptTemplates: make(map[string]*template.Template),
		subscribers:     make(map[chan *types.ClusterHealthReport]struct{}),
		profile:         resolveProfile(getEnvOrDefault("PROFILE", types.ProfileLive)),
	}

	// Initialize prompt templates
	analyzer.initPromptTemplates()

	// Initialize Prometheus metrics
	analyzer.initMetrics()
	analyzer.initIntelMetrics()

	// Initialize mock source; it does nothing until the profile is switched
	// to mock (either at startup via PROFILE=mock or at runtime via the API).
	interval := getDurationOrDefault("MOCK_INTERVAL", 20*time.Second)
	analyzer.mockSource = newMockSource(analyzer, interval)

	return analyzer, nil
}

func (a *Analyzer) getCollectorURL() string {
	a.configMu.RLock()
	defer a.configMu.RUnlock()
	return a.config.CollectorURL
}

func (a *Analyzer) setCollectorURL(url string) {
	a.configMu.Lock()
	a.config.CollectorURL = strings.TrimSpace(url)
	a.configMu.Unlock()
}

func (a *Analyzer) getLLMEndpoint() string {
	a.configMu.RLock()
	defer a.configMu.RUnlock()
	return a.config.LLMEndpoint
}

// resolveProfile normalizes the incoming profile string to a known value,
// defaulting to "live" for anything unrecognized. This keeps PROFILE=foo
// from producing undefined behavior.
func resolveProfile(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case types.ProfileMock:
		return types.ProfileMock
	default:
		return types.ProfileLive
	}
}

// getProfile returns the current profile ("live" or "mock").
func (a *Analyzer) getProfile() string {
	a.profileMu.RLock()
	defer a.profileMu.RUnlock()
	return a.profile
}

// setProfile changes the active profile. When transitioning into "mock" it
// immediately generates a mock report so the dashboard gets instant
// feedback; when transitioning out of "mock" it clears the current report so
// the live analysis loop can repopulate it on the next tick (and the
// dashboard shows an awaiting/diagnostic state in the meantime).
// Returns the newly-active profile or an error if the requested profile is
// not recognized.
func (a *Analyzer) setProfile(p string) (string, error) {
	normalized := resolveProfile(p)
	// We want to reject unknown values rather than silently coerce to live.
	if strings.ToLower(strings.TrimSpace(p)) != normalized {
		return "", fmt.Errorf("unknown profile %q (expected %q or %q)", p, types.ProfileLive, types.ProfileMock)
	}

	a.profileMu.Lock()
	previous := a.profile
	a.profile = normalized
	a.profileMu.Unlock()

	if previous == normalized {
		return normalized, nil
	}

	log.Info().Str("from", previous).Str("to", normalized).Msg("Profile switched")

	if normalized == types.ProfileMock {
		// Drop any live report — the dashboard should show mock data only.
		a.reportMu.Lock()
		a.latestReport = nil
		a.previousReport = nil
		a.reportMu.Unlock()
		// Populate ALL v7 handlers with synthetic data so every dashboard
		// page shows plausible content during the demo.
		a.mockSource.populateAllHandlers()
		// Generate an immediate mock health report.
		a.mockSource.generateAndBroadcast()
	} else {
		// Switched back to live. Clear all mock data so real scans start fresh.
		a.mockSource.clearAllHandlers()
		a.reportMu.Lock()
		a.latestReport = nil
		a.previousReport = nil
		a.reportMu.Unlock()
	}
	return normalized, nil
}

// recordCollectorSuccess / recordCollectorError / recordLLMSuccess /
// recordLLMError update diagnostics under a write lock. They're tiny
// helpers so the runAnalysis flow can just call them at decision points.
func (a *Analyzer) recordCollectorSuccess() {
	now := time.Now()
	a.diagMu.Lock()
	a.collectorReachable = true
	a.collectorLastOKAt = &now
	a.collectorLastError = ""
	a.diagMu.Unlock()
}

func (a *Analyzer) recordCollectorError(err error) {
	a.diagMu.Lock()
	a.collectorReachable = false
	a.collectorLastError = err.Error()
	a.diagMu.Unlock()
}

func (a *Analyzer) recordLLMSuccess() {
	now := time.Now()
	a.diagMu.Lock()
	a.llmReachable = true
	a.llmLastOKAt = &now
	a.llmLastError = ""
	a.diagMu.Unlock()
}

func (a *Analyzer) recordLLMError(err error) {
	a.diagMu.Lock()
	a.llmReachable = false
	a.llmLastError = err.Error()
	a.diagMu.Unlock()
}

// startLLMHealthWatcher probes the LLM endpoint in the background.
// When the endpoint is unreachable it logs a warning and retries every
// retryInterval. When it becomes reachable it re-runs model detection,
// re-initialises the llmClient on the rcaEngine, and logs the recovery.
// This means the analyzer never exits due to a missing LLM — it waits
// patiently and self-heals when Ollama (or any other provider) comes up.
func (a *Analyzer) startLLMHealthWatcher(ctx context.Context, llmCfg ucconfig.LLMConfig) {
	const (
		retryInterval   = 30 * time.Second
		healthyInterval = 5 * time.Minute
	)

	probe := func() bool {
		c := &http.Client{Timeout: 5 * time.Second}
		var url string
		switch llmCfg.Provider {
		case "ollama":
			url = strings.TrimSuffix(strings.TrimRight(llmCfg.Endpoint, "/"), "/v1") + "/api/tags"
		default:
			url = strings.TrimRight(llmCfg.Endpoint, "/")
		}
		resp, err := c.Get(url)
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode < 500
	}

	go func() {
		// Do an immediate probe so we don't wait 30 s for the first log line.
		reachable := probe()
		wasReachable := reachable

		if reachable {
			log.Info().
				Str("endpoint", llmCfg.Endpoint).
				Str("provider", llmCfg.Provider).
				Msg("LLM endpoint reachable at startup")
			a.recordLLMSuccess()
		} else {
			log.Warn().
				Str("endpoint", llmCfg.Endpoint).
				Str("provider", llmCfg.Provider).
				Dur("retry_in", retryInterval).
				Msg("LLM endpoint unreachable at startup — AI analysis paused; will retry")
			a.recordLLMError(fmt.Errorf("endpoint unreachable"))
		}

		ticker := time.NewTicker(retryInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				reachable = probe()

				switch {
				case reachable && !wasReachable:
					// Came back online — re-detect model and reinit client.
					model := AutoDetectModel(llmCfg.Provider, llmCfg.Endpoint, llmCfg.Model, llmCfg.APIKey)
					log.Info().
						Str("endpoint", llmCfg.Endpoint).
						Str("provider", llmCfg.Provider).
						Str("model", model).
						Msg("LLM endpoint recovered — AI analysis resuming")
					if a.rcaEngine != nil {
						updatedCfg := llmCfg
						updatedCfg.Model = model
						// Reuse the already-registered metrics (created in
						// NewRCAEngine on the served registry). Creating a fresh
						// set here previously emitted the wrong namespace
						// (hetu_llm_*) and risked duplicate registration.
						newClient := llmclient.NewClient(updatedCfg, a.rcaEngine.metrics)
						a.rcaEngine.mu.Lock()
						a.rcaEngine.llmClient = newClient
						a.rcaEngine.mu.Unlock()
					}
					a.recordLLMSuccess()
					ticker.Reset(healthyInterval)
					wasReachable = true

				case !reachable && wasReachable:
					// Just went offline.
					log.Warn().
						Str("endpoint", llmCfg.Endpoint).
						Str("provider", llmCfg.Provider).
						Dur("retry_in", retryInterval).
						Msg("LLM endpoint became unreachable — AI analysis paused; will retry")
					a.recordLLMError(fmt.Errorf("endpoint unreachable"))
					ticker.Reset(retryInterval)
					wasReachable = false

				case !reachable:
					// Still offline — log at Warn on every probe so operators see it.
					log.Warn().
						Str("endpoint", llmCfg.Endpoint).
						Str("provider", llmCfg.Provider).
						Dur("retry_in", retryInterval).
						Msg("LLM endpoint still unreachable — retrying")
				}
			}
		}
	}()
}

func (a *Analyzer) recordAnalysisOutcome(err error) {
	now := time.Now()
	a.diagMu.Lock()
	a.lastAnalysisAt = &now
	if err != nil {
		a.lastAnalysisError = err.Error()
	} else {
		a.lastAnalysisError = ""
	}
	a.diagMu.Unlock()
}

// buildReportStatus snapshots the current diagnostics into a ReportStatus
// block. The state is derived from the presence of scores and the
// reachability of the upstream dependencies.
func (a *Analyzer) buildReportStatus(hasScores bool) *types.ReportStatus {
	a.diagMu.RLock()
	defer a.diagMu.RUnlock()

	profile := a.getProfile()
	collectorURL := a.getCollectorURL()
	status := &types.ReportStatus{
		Profile:           profile,
		LastAnalysisAt:    a.lastAnalysisAt,
		LastAnalysisError: a.lastAnalysisError,
		Collector: types.ComponentHealth{
			Reachable: a.collectorReachable,
			Endpoint:  collectorURL,
			LastOKAt:  a.collectorLastOKAt,
			LastError: a.collectorLastError,
		},
		LLM: types.ComponentHealth{
			Reachable: a.llmReachable,
			Endpoint:  a.getLLMEndpoint(),
			LastOKAt:  a.llmLastOKAt,
			LastError: a.llmLastError,
		},
	}

	switch {
	case profile == types.ProfileMock:
		status.State = types.StateOK
		status.Message = "Demo mode: synthetic data is being served. No real cluster analysis is running."
	case hasScores:
		status.State = types.StateOK
		status.Message = "Live analysis is up to date."
	case a.lastAnalysisAt == nil:
		status.State = types.StateAwaiting
		status.Message = "Awaiting first cluster analysis."
	case !a.collectorReachable:
		status.State = types.StateError
		status.Message = "Collector unreachable — cannot fetch cluster telemetry."
	case !a.llmReachable:
		status.State = types.StateDegraded
		status.Message = "LLM unreachable — cluster telemetry is flowing but no AI insights are available."
	default:
		status.State = types.StateDegraded
		status.Message = "Scores unavailable — see lastAnalysisError for details."
	}

	return status
}

// initMetrics initializes Prometheus metrics with a custom registry
func (a *Analyzer) initMetrics() {
	a.registry = prometheus.NewRegistry()

	a.analysisRuns = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "cluster_intel_analysis_runs_total",
		Help: "Total number of analysis runs",
	})

	a.analysisErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "cluster_intel_analysis_errors_total",
		Help: "Total number of analysis errors",
	})

	a.analysisDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "cluster_intel_analysis_duration_seconds",
		Help:    "Duration of analysis runs",
		Buckets: prometheus.ExponentialBuckets(1, 2, 10),
	})

	a.llmTokensUsed = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "cluster_intel_llm_tokens_used_total",
		Help: "Total LLM tokens used",
	})

	a.healthScore = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "cluster_intel_health_score",
		Help: "Current cluster health score by dimension (overall, reliability, security, cost, architecture)",
	}, []string{"type"})

	a.registry.MustRegister(
		a.analysisRuns,
		a.analysisErrors,
		a.analysisDuration,
		a.llmTokensUsed,
		a.healthScore,
	)
}

// initPromptTemplates initializes the prompt templates
func (a *Analyzer) initPromptTemplates() {
	// Root cause analysis template
	rcaTemplate := `You are a Kubernetes SRE expert. Analyze the following cluster telemetry and identify issues.

## Cluster: {{.ClusterID}}
## Time: {{.Timestamp}}

## Correlated Warning Events ({{len .CorrelatedEvents}} total):
{{range .CorrelatedEvents}}
- [{{.Event.Type}}] {{.Event.Reason}}: {{.Event.InvolvedObject.Kind}}/{{.Event.InvolvedObject.Namespace}}/{{.Event.InvolvedObject.Name}}
  Message: {{.Event.Message}}
  Count: {{.Event.Count}}
  Logs:
  {{range .LogLines}}
    {{.}}
  {{end}}
{{end}}

## Resource Metrics Summary:
{{range .Metrics}}
- {{.ResourceType}}: {{.Resource.Namespace}}/{{.Resource.Name}}
  CPU: {{index .Metrics "cpu_millicores"}}m, Memory: {{index .Metrics "memory_bytes"}} bytes
{{end}}

Analyze and provide a JSON response with this structure:
{
  "issues": [
    {
      "severity": "critical|high|medium|low",
      "category": "reliability|security|cost|architecture",
      "title": "Brief title",
      "description": "Detailed description",
      "affectedResources": ["resource1", "resource2"],
      "rootCause": "Root cause analysis",
      "confidence": 0.0-1.0
    }
  ],
  "recommendations": [
    {
      "category": "reliability|security|cost|architecture",
      "title": "Recommendation title",
      "description": "What to do",
      "priority": 1-10,
      "estimatedSavings": 0.0,
      "effort": "low|medium|high",
      "risk": "low|medium|high"
    }
  ],
  "healthScores": {
    "reliability": 0-100,
    "security": 0-100,
    "cost": 0-100,
    "architecture": 0-100
  }
}

Only output valid JSON, no other text.`

	a.promptTemplates["rca"] = template.Must(template.New("rca").Parse(rcaTemplate))

	// Security analysis template
	securityTemplate := `You are a Kubernetes security expert. Analyze the cluster for security issues.

## Cluster: {{.ClusterID}}

## Pod Security Contexts:
{{.PodSecurityData}}

## RBAC Configuration:
{{.RBACData}}

## Network Policies:
{{.NetworkPolicies}}

Identify security vulnerabilities and provide JSON response:
{
  "findings": [
    {
      "severity": "critical|high|medium|low",
      "category": "rbac|network|pod-security|image|secrets",
      "title": "Finding title",
      "description": "Detailed description",
      "affectedResources": ["resource1"],
      "cisControl": "CIS control number",
      "remediation": "How to fix"
    }
  ],
  "securityScore": 0-100
}

Only output valid JSON.`

	a.promptTemplates["security"] = template.Must(template.New("security").Parse(securityTemplate))

	// Cost optimization template
	costTemplate := `You are a cloud cost optimization expert for Kubernetes.

## Cluster: {{.ClusterID}}

## Resource Utilization:
{{range .Metrics}}
- {{.Resource.Namespace}}/{{.Resource.Name}}
  Requested CPU: {{index .Metrics "cpu_requested_millicores"}}m, Used CPU: {{index .Metrics "cpu_millicores"}}m
  Requested Memory: {{index .Metrics "memory_requested_bytes"}} bytes, Used Memory: {{index .Metrics "memory_bytes"}} bytes
{{end}}

## Cost Context:
- Cost per CPU core/hour: ${{.CostPerCore}}
- Cost per GB memory/hour: ${{.CostPerGB}}

Identify cost optimization opportunities. Provide JSON:
{
  "recommendations": [
    {
      "type": "right-sizing|idle-resource|spot-candidate",
      "title": "Recommendation",
      "description": "Details",
      "affectedResources": ["resource1"],
      "monthlySavings": 0.0,
      "confidence": 0.0-1.0
    }
  ],
  "totalPotentialSavings": 0.0,
  "costEfficiencyScore": 0-100
}

Only output valid JSON.`

	a.promptTemplates["cost"] = template.Must(template.New("cost").Parse(costTemplate))
}

// Start begins the analyzer service
func (a *Analyzer) Start(ctx context.Context) error {
	log.Info().
		Str("cluster", a.config.ClusterID).
		Str("profile", a.getProfile()).
		Msg("Starting analyzer")

	// Start analysis loop. It no-ops while the profile is "mock" — we still
	// keep it running so a switch back to "live" takes effect on the next
	// tick without having to restart any goroutines.
	a.wg.Add(1)
	go a.analysisLoop(ctx)

	// Start the mock source goroutine. It also no-ops while the profile is
	// "live"; switching to "mock" is sufficient to make it produce data.
	a.mockSource.Start(ctx)

	// If the initial profile is "mock", emit a first synthetic report
	// immediately so the dashboard doesn't have to wait for the first tick.
	if a.getProfile() == types.ProfileMock {
		a.mockSource.generateAndBroadcast()
	}

	// Start background scanners (security, pod health, anomaly, optimizers).
	// These populate the v7 feature pages with real data from K8s API and
	// Prometheus. They're no-ops when the profile is "mock".
	a.wg.Add(1)
	go a.startBackgroundScans(ctx)

	// Periodic TTL/max-size eviction so the in-memory handler maps stay
	// bounded over long runtimes.
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		a.startEvictionLoop(ctx)
	}()

	// Errors plan audit #2 + #4 — 60s loop that (a) runs near-duplicate
	// detection if enabled and (b) fires rate-spike / umbrella-fault
	// analysis triggers. Both are cheap no-ops when their preconditions
	// aren't met (scan skipped on !Enabled; triggerAnalysis nil-checks
	// its hook + per-fp throttle).
	a.wg.Add(1)
	go a.errorsBackgroundLoop(ctx)

	// Start HTTP servers
	a.wg.Add(2)
	go a.serveMetrics()
	go a.serveAPI()

	return nil
}

// errorsBackgroundLoop runs error-feature background work on a fixed
// cadence. Scope is deliberately small (scan + triggers + one audit
// log every minute) so a failure here is bounded and visible.
func (a *Analyzer) serveMetrics() {
	defer a.wg.Done()

	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(a.registry, promhttp.HandlerOpts{}))

	a.metricsServer = &http.Server{
		Addr:              fmt.Sprintf("%s:%d", a.config.BindAddress, a.config.MetricsPort),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second, // G112 — block Slowloris
	}

	log.Info().Int("port", a.config.MetricsPort).Msg("Starting metrics server")
	if err := a.metricsServer.ListenAndServe(); err != http.ErrServerClosed {
		log.Error().Err(err).Msg("Metrics server error")
	}
}

// serveAPI starts the API server
func (a *Analyzer) serveAPI() {
	defer a.wg.Done()

	mux := http.NewServeMux()

	// Health endpoints. /healthz is liveness only (process up);
	// /readyz reflects whether the analyzer has published any report yet.
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("/readyz", a.handleReadyz)

	// API endpoints
	mux.HandleFunc("/api/v1/health", a.handleHealthReport)
	mux.HandleFunc("/api/v1/health/breakdown", a.handleHealthBreakdown)
	mux.HandleFunc("GET /api/v1/health/breakdown/{dimension}/{ruleIndex}", a.handleRuleBreakdown)
	mux.HandleFunc("GET /api/v1/health/resource-impact", a.handleResourceImpact)
	mux.HandleFunc("/api/v1/scores", a.handleScores)
	mux.HandleFunc("/api/v1/recommendations", a.handleRecommendations)
	mux.HandleFunc("/api/v1/issues", a.handleIssues)
	mux.HandleFunc("/api/v1/health/stream", a.handleHealthStream)
	mux.HandleFunc("/api/v1/analysis/trigger", a.handleTriggerAnalysis)
	mux.HandleFunc("/api/v1/events/timeline", a.handleTimeline)
	mux.HandleFunc("/api/v1/history", a.handleHistory)
	mux.HandleFunc("/api/v1/dns/health", a.handleDNSHealth)
	mux.HandleFunc("/api/v1/pods/", a.handlePodLogs)
	// Profile + diagnostics
	mux.HandleFunc("/api/v1/profile", a.handleProfile)
	mux.HandleFunc("/api/v1/collector", a.handleCollector)
	mux.HandleFunc("/api/v1/config", a.handleConfig)
	mux.HandleFunc("/api/v1/status", a.handleStatus)
	mux.HandleFunc("POST /api/v1/errors/analyze", a.handleErrorsAnalyze)

	// v7 Phase 3: Error aggregator routes
	if a.errorAggregator != nil {
		a.errorAggregator.RegisterRoutes(mux)
	}

	// v7 Phase 4: LB log aggregator routes
	if a.lbLogAggregator != nil {
		a.lbLogAggregator.RegisterRoutes(mux)
	}

	// Ingress scanner routes
	if a.ingressScanner != nil {
		a.ingressScanner.RegisterRoutes(mux)
	}

	// v7 Phase 6: Optimizer routes
	if a.optimizerRegistry != nil {
		a.optimizerRegistry.RegisterRoutes(mux)
	}

	// v7 Phase 7: Anomaly detection routes
	if a.anomalyDetector != nil {
		a.anomalyDetector.RegisterRoutes(mux)
	}

	// v7 Phase 8: Security scanner routes
	if a.securityScanner != nil {
		a.securityScanner.RegisterRoutes(mux)
	}
	mux.HandleFunc("GET /api/v1/security/vulnerabilities", a.handleTrivyVulnerabilities)
	mux.HandleFunc("GET /api/v1/system/capabilities", a.handleSystemCapabilities)
	mux.HandleFunc("GET /api/v1/storage/status", a.handleStorageStatus)
	mux.HandleFunc("GET /api/v1/storage/errors", a.handleStorageErrors)
	if a.awsNetwork != nil {
		a.awsNetwork.RegisterRoutes(mux)
	}
	if a.multiCluster != nil {
		a.multiCluster.RegisterRoutes(mux)
	}

	// v7 Phase 10: Pod health routes
	if a.podHealthScanner != nil {
		a.podHealthScanner.RegisterRoutes(mux)
	}

	// LLM config API
	if a.llmConfigAPI != nil {
		a.llmConfigAPI.RegisterRoutes(mux)
	}

	// Initial guided setup wizard API
	if a.setupAPI != nil {
		a.setupAPI.RegisterRoutes(mux)
	}

	// Embedding config API + AI Chat (RAG) routes
	if a.embedConfigAPI != nil {
		a.embedConfigAPI.RegisterRoutes(mux)
	}
	if a.chatEngine != nil {
		a.chatEngine.RegisterRoutes(mux)
	}
	if a.agentHarness != nil {
		a.agentHarness.RegisterRoutes(mux)
		a.agentHarness.RegisterMCPRoutes(mux, func(tool, tier string, args map[string]any) {
			if a.pgPersister != nil {
				a.pgPersister.RecordAudit(context.Background(), "mcp", "tool.call", tool, map[string]any{"tier": tier, "args": args})
			}
		})
	}
	a.pgPersister.RegisterRoutes(mux)
	a.alertDispatch.RegisterRoutes(mux)
	a.awsCorrelation.RegisterRoutes(mux)
	registerCostRoutes(mux)

	// v7 Phase 5: Correlator + RCA routes
	if a.correlator != nil {
		a.correlator.RegisterRoutes(mux)
	}
	if a.rcaEngine != nil {
		a.rcaEngine.RegisterRoutes(mux)
	}

	// v7 Phase 1: Workload browser routes
	if a.workloadHandler != nil {
		a.workloadHandler.RegisterRoutes(mux)

		// v7 Phase 2: WS routes (logs, exec) + write actions
		execEnabled := getEnvOrDefault("EXEC_ENABLED", "false") == "true"
		writeEnabled := getEnvOrDefault("WRITE_ACTIONS_ENABLED", "false") == "true"
		protectedStr := getEnvOrDefault("PROTECTED_NAMESPACES", "kube-system,kube-public,kube-node-lease")
		execCmdsStr := getEnvOrDefault("EXEC_ALLOWED_COMMANDS", "/bin/sh,/bin/bash,/bin/ash")
		var restCfg *rest.Config
		if a.workloadHandler.restConfig == nil {
			// Try to get restConfig from the K8s client setup
			if rc, err := rest.InClusterConfig(); err == nil {
				restCfg = rc
			}
		} else {
			restCfg = a.workloadHandler.restConfig
		}
		a.workloadHandler.RegisterWSRoutes(mux, restCfg, wsConfig{
			ExecEnabled:         execEnabled,
			ExecAllowedCommands: strings.Split(execCmdsStr, ","),
			WriteEnabled:        writeEnabled,
			ProtectedNamespaces: strings.Split(protectedStr, ","),
		})
		log.Info().
			Bool("exec", execEnabled).
			Bool("writeActions", writeEnabled).
			Msg("Registered workload browser API routes")
	}

	// Configure CORS from environment
	allowedOriginsStr := getEnvOrDefault("CORS_ALLOWED_ORIGINS", "")
	if strings.TrimSpace(allowedOriginsStr) == "" {
		a.unifiedDiagMu.RLock()
		ucfg := a.unifiedCfg
		a.unifiedDiagMu.RUnlock()
		if len(ucfg.Analyzer.CORSAllowedOrigins) > 0 {
			allowedOriginsStr = strings.Join(ucfg.Analyzer.CORSAllowedOrigins, ",")
		}
	}
	if strings.TrimSpace(allowedOriginsStr) == "" {
		allowedOriginsStr = "*"
	}
	allowedOrigins := strings.Split(allowedOriginsStr, ",")
	for i := range allowedOrigins {
		allowedOrigins[i] = strings.TrimSpace(allowedOrigins[i])
	}

	corsMiddleware := mw.CORS(mw.CORSConfig{
		AllowedOrigins: allowedOrigins,
		AllowedMethods: []string{"GET", "POST", "OPTIONS"},
		AllowedHeaders: []string{"Content-Type", "Authorization"},
	})

	// Add rate limiting: 100 requests per second, burst of 200
	limiter := mw.NewRateLimiter(100, time.Second, 200)
	rateLimitMiddleware := mw.RateLimit(limiter)

	// Chain middleware: rate limit -> CORS -> auth -> request logger -> mux
	handler := rateLimitMiddleware(corsMiddleware(apiAuthMiddleware(logger.RequestLogger(mux))))

	a.apiServer = &http.Server{
		Addr:              fmt.Sprintf("%s:%d", a.config.BindAddress, a.config.APIPort),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second, // G112 — block Slowloris
	}

	log.Info().Int("port", a.config.APIPort).Msg("Starting API server")
	if err := a.apiServer.ListenAndServe(); err != http.ErrServerClosed {
		log.Error().Err(err).Msg("API server error")
	}
}

// handleHealthReport returns the full health report. If no report has been
// produced yet, returns a synthetic diagnostic report (200 OK) rather than a
// 503 so the dashboard can render the status block and help the operator
// understand why data is missing.
func (a *Analyzer) Stop() {
	log.Info().Msg("Stopping analyzer")
	close(a.stopCh)

	// Stop the mock source goroutine (no-op if it never started).
	if a.mockSource != nil {
		a.mockSource.Stop()
	}

	// Gracefully shut down HTTP servers with a 5-second timeout
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if a.apiServer != nil {
		if err := a.apiServer.Shutdown(shutdownCtx); err != nil {
			log.Error().Err(err).Msg("API server shutdown error")
		}
	}
	if a.metricsServer != nil {
		if err := a.metricsServer.Shutdown(shutdownCtx); err != nil {
			log.Error().Err(err).Msg("Metrics server shutdown error")
		}
	}

	a.wg.Wait()
}

func runHealthcheck(port int) int {
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port))
	if err != nil {
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return 0
	}
	return 1
}

func main() {
	healthcheck := flag.Bool("healthcheck", false, "probe local /healthz endpoint and exit")
	flag.Parse()
	if *healthcheck {
		os.Exit(runHealthcheck(getEnvIntOrDefault("API_PORT", 8080)))
	}

	// Configure logging
	logger.InitWithService(os.Getenv("LOG_LEVEL"), os.Getenv("LOG_FORMAT"), "hetu-analyzer")

	// v7: Load layered unified config (base + runtime override) in relaxed mode
	// so the service can start even if config files are missing/invalid.
	basePath, overridePath := ucconfig.ResolvePathsFromEnv("/etc/hetu/config.yaml", "/etc/hetu/runtime.yaml")
	ucfg, udiag := ucconfig.LoadLayeredRelaxed(basePath, overridePath)
	if len(udiag.Errors) > 0 || len(udiag.Warnings) > 0 {
		log.Warn().
			Strs("errors", udiag.Errors).
			Strs("warnings", udiag.Warnings).
			Msg("Unified config loaded with diagnostics")
	} else {
		log.Info().Str("cluster", ucfg.Cluster.ID).Msg("Loaded unified config")
	}

	// Load configuration
	config := Config{
		ClusterID:   coalesce(getEnvOrDefault("CLUSTER_ID", ""), ucfg.Cluster.ID, "default"),
		BindAddress: coalesce(getEnvOrDefault("BIND_ADDRESS", ""), ucfg.Server.BindAddress, "0.0.0.0"),
		// Do not hardcode a K8s-DNS default (e.g. http://collector:8080) because
		// it breaks local runs and LAN demos. Configure this explicitly via
		// COLLECTOR_URL (or set it through your deployment config).
		CollectorURL: coalesce(getEnvOrDefault("COLLECTOR_URL", ""), ucfg.Analyzer.CollectorURL, ""),
		// Persisted runtime config (written by /setup or Settings UI) takes precedence
		// over container env defaults so updates/restarts never clobber user settings.
		LLMBackend:       coalesce(ucfg.LLM.Provider, getEnvOrDefault("LLM_PROVIDER", ""), getEnvOrDefault("LLM_BACKEND", ""), "openai"),
		LLMEndpoint:      coalesce(ucfg.LLM.Endpoint, getEnvOrDefault("LLM_ENDPOINT", ""), "https://api.openai.com/v1"),
		LLMModel:         coalesce(ucfg.LLM.Model, getEnvOrDefault("LLM_MODEL", ""), "gpt-4-turbo"),
		LLMAPIKey:        coalesce(ucfg.LLM.APIKey, os.Getenv("LLM_API_KEY"), loadPersistedAPIKey()),
		AnalysisInterval: coalesceDuration(getEnvOrDefault("ANALYSIS_INTERVAL", ""), ucfg.Analyzer.AnalysisInterval, 5*time.Minute),
		MetricsPort:      getEnvIntOrDefault("METRICS_PORT", ucfg.Server.MetricsPort),
		APIPort:          getEnvIntOrDefault("API_PORT", ucfg.Server.APIPort),
		MaxTokens:        getEnvIntOrDefault("LLM_MAX_TOKENS", ucfg.LLM.MaxTokens),
		Temperature:      getEnvFloatOrDefault("LLM_TEMPERATURE", ucfg.LLM.Temperature),
		DailyTokenBudget: getEnvIntOrDefault("LLM_DAILY_TOKEN_BUDGET", ucfg.LLM.DailyTokenBudget),
	}

	// Validate LLM configuration — local OpenAI-compatible servers (Ollama/llama.cpp/vLLM)
	// often run without an API key, so only warn for hosted HTTPS endpoints.
	if config.LLMAPIKey == "" && strings.HasPrefix(config.LLMEndpoint, "https://") {
		log.Warn().Str("endpoint", config.LLMEndpoint).Msg("LLM_API_KEY not set for HTTPS endpoint; requests may return 401")
	}

	// Create analyzer
	analyzer, err := NewAnalyzer(config)
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to create analyzer")
	}
	analyzer.unifiedDiagMu.Lock()
	analyzer.unifiedDiag = udiag
	analyzer.unifiedDiagMu.Unlock()
	// Cache the effective unified config for config APIs.
	analyzer.unifiedDiagMu.Lock()
	// Note: unifiedDiagMu also protects unifiedCfg to avoid adding another lock.
	analyzer.unifiedCfg = ucfg
	analyzer.unifiedDiagMu.Unlock()
	analyzer.configStore = NewDefaultConfigStore()

	// v7 Phase 3: Error aggregator
	analyzer.errorAggregator = NewErrorAggregator()

	// v7 Phase 4: LB log aggregator
	analyzer.lbLogAggregator = NewLBLogAggregator()

	// LLM config API (for UI settings page)
	analyzer.llmConfigAPI = NewLLMConfigAPI(
		config.LLMBackend, config.LLMEndpoint, config.LLMModel, config.LLMAPIKey,
		config.MaxTokens, config.Temperature, 1000000,
	)
	analyzer.llmConfigAPI.onUpdate = analyzer.applyLLMUpdate

	// Initial setup wizard API (Jenkins-style one-time token + Zabbix-style stepper)
	analyzer.setupAPI = NewSetupAPI(analyzer)

	// v7 Phase 6-10: Optimizers, anomaly, security, pod health
	promURL := coalesce(os.Getenv("PROMETHEUS_URL"), os.Getenv("PROMETHEUS_ENDPOINT"), "")
	analyzer.optimizerRegistry = NewOptimizerRegistry(promURL, config.ClusterID)
	analyzer.anomalyDetector = NewAnomalyDetector(promURL, config.ClusterID)

	// v7 Phase 5: Correlator + RCA
	// Build RCA LLM config from the analyzer's resolved runtime config (env vars
	// take precedence over unified config). This ensures the RCA engine uses the
	// same model as the main analyzer — no hardcoded "llama3" fallback.
	analyzer.correlator = NewCorrelator(config.ClusterID, 5*time.Minute)

	// Errors plan Phase 1.5 — context panel: let the error aggregator
	// fan out to incidents + recommendations for the same target. Wired
	// after both subsystems exist; nil-safe at the call site.
	analyzer.errorAggregator.AttachContext(analyzer.correlator, analyzer.optimizerRegistry)

	// Errors plan Phase 1.6 — Prometheus instrumentation on the
	// errors path. Uses the analyzer's existing custom registry so
	// metrics show up under /metrics alongside cluster_intel_*.
	analyzer.errorAggregator.AttachMetrics(analyzer.registry, "cluster_intel")

	// Errors plan Phase 3.2 — async LLM analysis on new groups (and
	// future spike triggers). The closure honours the dailyTokenBudget
	// gate via the existing rcaEngine.tokensUsed accounting; if the LLM
	// is unconfigured, every call short-circuits.
	analyzer.errorAggregator.AttachAnalyzer(analyzer.runErrorGroupAnalysis)

	// Audit v2 #4 (new gap) — operator-facing activation for the
	// embedding-backed near-dup scorer. Controlled by env vars so
	// operators don't have to edit code to flip the feature on:
	//
	//   ERRORS_NEARDUP_MODE            off|shadow|auto   (default off)
	//   ERRORS_NEARDUP_THRESHOLD       0.0..1.0          (default 0.85)
	//   ERRORS_EMBEDDING_ENDPOINT      URL of embeddings backend
	//   ERRORS_EMBEDDING_MODEL         model name
	//   ERRORS_EMBEDDING_API_KEY       optional bearer token
	//   ERRORS_EMBEDDING_API           openai|ollama|auto (default auto)
	//
	// When endpoint+model are both set, the scorer is wired; otherwise
	// the scanner falls back to the deterministic token-set cosine.
	configureNearDupFromEnv(analyzer.errorAggregator)

	rcaLLMCfg := ucfg.LLM
	if config.LLMBackend != "" {
		rcaLLMCfg.Provider = config.LLMBackend
	}
	if config.LLMEndpoint != "" {
		rcaLLMCfg.Endpoint = config.LLMEndpoint
	}
	if config.LLMModel != "" {
		rcaLLMCfg.Model = config.LLMModel
	}
	if config.LLMAPIKey != "" {
		rcaLLMCfg.APIKey = config.LLMAPIKey
	}
	if config.MaxTokens > 0 {
		rcaLLMCfg.MaxTokens = config.MaxTokens
	}
	if config.Temperature > 0 {
		rcaLLMCfg.Temperature = config.Temperature
	}
	// For the Ollama provider, the LLM client adds /api/chat to the base
	// endpoint. Strip /v1 suffix if present to avoid /v1/api/chat (404).
	if rcaLLMCfg.Provider == "ollama" {
		rcaLLMCfg.Endpoint = strings.TrimSuffix(rcaLLMCfg.Endpoint, "/v1")
	}
	// Smart model router: probe the endpoint and auto-select the best
	// available model if the configured one doesn't exist.
	rcaLLMCfg.Model = AutoDetectModel(rcaLLMCfg.Provider, rcaLLMCfg.Endpoint, rcaLLMCfg.Model, rcaLLMCfg.APIKey)
	analyzer.rcaEngine = NewRCAEngine(rcaLLMCfg, analyzer.correlator, analyzer.registry)
	analyzer.rcaEngine.SetHealthReporter(func() *types.ClusterHealthReport {
		analyzer.reportMu.RLock()
		defer analyzer.reportMu.RUnlock()
		return analyzer.latestReport
	})
	// Rate-limited auto-RCA: only analyze 1 incident at a time to avoid
	// overwhelming the LLM with hundreds of concurrent requests.
	rcaQueue := make(chan int64, 100)
	go func() {
		for id := range rcaQueue {
			if analyzer.rcaEngine != nil && analyzer.rcaEngine.llmClient != nil {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
				if _, err := analyzer.rcaEngine.Analyze(ctx, id); err != nil {
					log.Warn().Err(err).Int64("incident", id).Msg("Auto-RCA failed")
				}
				cancel()
			}
		}
	}()
	analyzer.correlator.onNewIncident = func(incidentID int64) {
		inc := analyzer.correlator.GetIncident(incidentID)
		if inc != nil {
			if inc.Severity == "critical" || inc.Severity == "high" {
				go func() {
					actx, acancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer acancel()
					_ = analyzer.alertDispatch.Dispatch(actx, inc.Severity, fmt.Sprintf("INC-%d", inc.ID), inc.Summary)
				}()
			}
			if analyzer.pgPersister != nil {
				go analyzer.pgPersister.RecordAudit(context.Background(), "correlator", "incident.created", fmt.Sprintf("INC-%d", inc.ID), map[string]any{
					"severity": inc.Severity,
					"summary":  inc.Summary,
				})
			}
		}
		select {
		case rcaQueue <- incidentID:
		default:
			// Queue full — skip this incident's RCA to prevent backpressure
		}
	}

	// v7 Phase 1: Initialize K8s clients for the workload browser.
	// Tries in-cluster first, falls back to kubeconfig.
	restCfg, k8sErr := rest.InClusterConfig()
	if k8sErr != nil {
		kubeconfigPath := os.Getenv("KUBECONFIG")
		if kubeconfigPath == "" {
			kubeconfigPath = os.Getenv("HOME") + "/.kube/config"
		}
		restCfg, k8sErr = clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	}
	if k8sErr != nil {
		log.Warn().Err(k8sErr).Msg("K8s client init failed — workload browser disabled")
	} else {
		cs, _ := kubernetes.NewForConfig(restCfg)
		dyn, _ := dynamic.NewForConfig(restCfg)
		disc, _ := discovery.NewDiscoveryClientForConfig(restCfg)
		if cs != nil && dyn != nil && disc != nil {
			analyzer.workloadHandler = NewWorkloadHandler(cs, dyn, disc)
			analyzer.workloadHandler.restConfig = restCfg
			analyzer.securityScanner = NewSecurityScanner(cs)
			analyzer.podHealthScanner = NewPodHealthScanner(cs)
			analyzer.ingressScanner = NewIngressScanner(cs)
			log.Info().Msg("Workload browser + security + pod health enabled")
		}
	}

	// Wire Phase 2 enrichment sources into the RCA engine so buildPrompt can
	// include live K8s events, pod logs, and Prometheus metrics.
	if analyzer.rcaEngine != nil && analyzer.workloadHandler != nil {
		analyzer.rcaEngine.SetEnrichmentSources(analyzer.workloadHandler.Clientset(), promURL)
	}

	// Signal-time log capture: fetch pod logs when a signal arrives, before pod restarts.
	// Uses a 2-second per-pod deadline so ingestion is not materially delayed.
	if analyzer.correlator != nil && analyzer.workloadHandler != nil {
		cs := analyzer.workloadHandler.Clientset()
		analyzer.correlator.SetSignalEnricher(func(ctx context.Context, sig *Signal) {
			if snippet := rcaFetchPodLogs(ctx, cs, sig.Namespace, sig.Pod); snippet != "" {
				sig.LogSnippet = truncate(snippet, 500)
			}
		})
	}

	// Phase 4: wire Qdrant vector store for semantic similar-incident search.
	// Uses the same Ollama server as the main LLM for embeddings.
	if analyzer.rcaEngine != nil {
		qdrantURL := coalesce(os.Getenv("QDRANT_URL"), "")
		embedModel := coalesce(os.Getenv("QDRANT_EMBED_MODEL"), "nomic-embed-text")
		if qdrantURL != "" {
			embedScorer := NewEmbeddingScorerAuto(rcaLLMCfg.Endpoint, embedModel, rcaLLMCfg.APIKey, nil)
			vs := NewVectorStore(qdrantURL, embedScorer)
			analyzer.rcaEngine.SetVectorStore(vs)
			log.Info().Str("qdrant", qdrantURL).Str("embedModel", embedModel).Msg("Vector store enabled")
		}
	}

	// AI Chat (RAG): embedding config, knowledge base, and chat engine.
	// The embedding endpoint/key default to the chat LLM's when not set
	// separately (common when one Ollama server hosts both models).
	{
		qdrantURL := coalesce(os.Getenv("QDRANT_URL"), "")
		embedEndpoint := coalesce(os.Getenv("EMBEDDING_ENDPOINT"), "")
		embedModel := coalesce(os.Getenv("EMBEDDING_MODEL"), os.Getenv("QDRANT_EMBED_MODEL"), "nomic-embed-text")
		embedProvider := coalesce(os.Getenv("EMBEDDING_API"), "auto")
		embedKey := coalesce(os.Getenv("EMBEDDING_API_KEY"), "")

		analyzer.embedConfigAPI = NewEmbeddingConfigAPI(embedProvider, embedEndpoint, embedModel, embedKey)

		buildKB := func() *KBStore {
			st := analyzer.embedConfigAPI.State()
			emb := buildKBEmbedder(st, analyzer.embedConfigAPI.APIKey(), rcaLLMCfg.Endpoint, rcaLLMCfg.APIKey)
			if emb == nil || qdrantURL == "" {
				return nil
			}
			return NewKBStore(qdrantURL, emb)
		}
		analyzer.kbStore = buildKB()

		if analyzer.workloadHandler != nil {
			analyzer.chatEngine = NewChatEngine(analyzer, analyzer.kbStore, analyzer.workloadHandler.Clientset(), promURL, analyzer.embedConfigAPI)
		} else {
			analyzer.chatEngine = NewChatEngine(analyzer, analyzer.kbStore, nil, promURL, analyzer.embedConfigAPI)
		}
		var harnessCS kubernetes.Interface
		if analyzer.workloadHandler != nil {
			harnessCS = analyzer.workloadHandler.Clientset()
		}
		analyzer.agentHarness = BuildDefaultAgentHarness(analyzer, harnessCS)
		if analyzer.rcaEngine != nil {
			analyzer.rcaEngine.SetAgentHarness(analyzer.agentHarness)
		}

		reindex := func(kb *KBStore) {
			if kb == nil {
				return
			}
			go func() {
				ictx, icancel := context.WithTimeout(context.Background(), 10*time.Minute)
				defer icancel()
				if _, err := kb.IndexRepoDocs(ictx, getEnvOrDefault("KB_DOCS_DIR", "docs")); err != nil {
					log.Warn().Err(err).Msg("chat: KB index failed")
				}
			}()
		}

		analyzer.embedConfigAPI.onUpdate = func(state EmbeddingConfigState, apiKey string) {
			kb := buildKB()
			analyzer.kbStore = kb
			if analyzer.chatEngine != nil {
				analyzer.chatEngine.SetKB(kb)
			}
			reindex(kb)
		}

		// Best-effort startup index of repo docs (no-op if the dir is absent).
		reindex(analyzer.kbStore)

		log.Info().
			Bool("kbEnabled", analyzer.kbStore != nil).
			Str("embedModel", embedModel).
			Msg("AI chat engine initialised")
	}

	// Setup context
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start LLM health watcher — probes the endpoint in the background,
	// logs when unreachable, and self-heals when it comes back. The analyzer
	// never exits because the LLM is down.
	if rcaLLMCfg.Endpoint != "" {
		analyzer.startLLMHealthWatcher(ctx, rcaLLMCfg)
	}

	analyzer.alertDispatch = NewAlertDispatcherFromEnv()
	analyzer.awsCorrelation = NewAWSCorrelationServiceFromEnv()

	// Optional PostgreSQL persistence across restarts and Hetu updates.
	analyzer.pgPersister = OpenPGPersisterFromEnv(ctx)
	analyzer.chAnalytics = OpenClickHouseAnalyticsFromEnv(ctx)
	if analyzer.chAnalytics != nil && analyzer.errorAggregator != nil {
		analyzer.errorAggregator.AttachIngestHook(
			analyzer.chAnalytics.StartErrorIngestSink(ctx, config.ClusterID, 512),
		)
	}
	analyzer.awsNetwork = NewAWSNetworkAnalyzer(5000)
	analyzer.multiCluster = NewMultiClusterRegistry(maxRegisteredClusters)
	if analyzer.pgPersister != nil {
		analyzer.pgPersister.RestoreAll(ctx, analyzer)
		analyzer.pgPersister.StartLoop(ctx, analyzer)
		if analyzer.workloadHandler != nil {
			analyzer.workloadHandler.auditSink = func(actor, action, resource string, details map[string]any) {
				analyzer.pgPersister.RecordAudit(context.Background(), actor, action, resource, details)
			}
		}
	}

	// Start durable NATS JetStream consumers when NATS is enabled (SRE-02).
	// When LEADER_ELECTION_ENABLED=true, only the active Lease leader runs them (SRE-08).
	if ucfg.Bus.NATS.Enabled {
		go func() {
			var cs kubernetes.Interface
			if analyzer.workloadHandler != nil {
				cs = analyzer.workloadHandler.clientset
			}
			runWithLeaderElection(ctx, cs, func(lctx context.Context) {
				analyzer.startNATSConsumers(lctx, ucfg.Bus.NATS)
			})
		}()
	}

	// Start analyzer
	if err := analyzer.Start(ctx); err != nil {
		log.Fatal().Err(err).Msg("Failed to start analyzer")
	}

	// Wait for shutdown
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	sig := <-sigCh
	log.Info().Str("signal", sig.String()).Msg("Received shutdown signal")

	if analyzer.pgPersister != nil {
		analyzer.pgPersister.SaveAll(context.Background(), analyzer)
		analyzer.pgPersister.Close()
	}
	cancel()
	analyzer.Stop()
	log.Info().Msg("Analyzer stopped")
}
