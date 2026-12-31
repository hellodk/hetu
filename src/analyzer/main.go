// Package main implements the K8s Cluster Intelligence Engine analyzer.
// It processes telemetry data and generates AI-powered insights.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"text/template"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog/log"
	"gopkg.in/yaml.v3"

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
func (a *Analyzer) errorsBackgroundLoop(ctx context.Context) {
	defer a.wg.Done()
	if a.errorAggregator == nil {
		return
	}
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.stopCh:
			return
		case <-ticker.C:
			// Near-dup scan (no-op when Enabled=false). Returns a report
			// we log a summary of so operators can see what it found.
			report := a.errorAggregator.ScanNearDuplicates()
			spikes, umbrellas := a.errorAggregator.ScanTriggers()
			// Audit v2 #5 — always record the pulse so /metrics can
			// prove the loop is alive even when nothing fired.
			a.errorAggregator.ObserveScanTick(spikes, umbrellas, len(report.Suggestions))
			if len(report.Suggestions) > 0 || spikes > 0 || umbrellas > 0 {
				log.Info().
					Int("nearDupSuggestions", len(report.Suggestions)).
					Int("rateSpikes", spikes).
					Int("umbrellaFaults", umbrellas).
					Msg("errors background loop tick")
			}
		}
	}
}

// analysisLoop runs periodic analysis
func (a *Analyzer) analysisLoop(ctx context.Context) {
	defer a.wg.Done()

	// Run initial analysis
	a.runAnalysis(ctx)

	ticker := time.NewTicker(a.config.AnalysisInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-a.stopCh:
			return
		case <-ticker.C:
			a.runAnalysis(ctx)
		}
	}
}

// ---------------------------------------------------------------------------
// Background scanners — populate Security, Pod Health, Anomaly, Optimization,
// Errors, and Incidents pages from existing K8s API and Prometheus data.
// ---------------------------------------------------------------------------

// startBackgroundScans runs the v7 scanners on independent intervals. Each
// scan runs only when the profile is "live" — mock mode generates its own
// synthetic data. After each scan, findings are bridged into the Correlator
// as Signals so the Incidents page receives correlated data.
func (a *Analyzer) startBackgroundScans(ctx context.Context) {
	defer a.wg.Done()

	a.unifiedDiagMu.RLock()
	ucfg := a.unifiedCfg
	a.unifiedDiagMu.RUnlock()

	secInterval := coalesceDuration(getEnvOrDefault("SCAN_SECURITY_INTERVAL", ""), ucfg.Analyzer.ScanSecurityInterval, 5*time.Minute)
	podInterval := coalesceDuration(getEnvOrDefault("SCAN_PODHEALTH_INTERVAL", ""), ucfg.Analyzer.ScanPodHealthInterval, 2*time.Minute)
	anomalyInterval := coalesceDuration(getEnvOrDefault("SCAN_ANOMALY_INTERVAL", ""), ucfg.Analyzer.ScanAnomalyInterval, 3*time.Minute)
	optInterval := coalesceDuration(getEnvOrDefault("SCAN_OPTIMIZER_INTERVAL", ""), ucfg.Analyzer.ScanOptimizerInterval, 10*time.Minute)

	secTicker := time.NewTicker(secInterval)
	podTicker := time.NewTicker(podInterval)
	anomalyTicker := time.NewTicker(anomalyInterval)
	optTicker := time.NewTicker(optInterval)
	defer secTicker.Stop()
	defer podTicker.Stop()
	defer anomalyTicker.Stop()
	defer optTicker.Stop()

	log.Info().
		Dur("security", secInterval).
		Dur("podHealth", podInterval).
		Dur("anomaly", anomalyInterval).
		Dur("optimizer", optInterval).
		Msg("Background scanners started")

	// Run all scans once immediately at startup.
	a.runSecurityScan(ctx)
	a.runPodHealthScan(ctx)
	a.runIngressScan(ctx)
	a.runAnomalyDetection()
	a.runOptimizers()

	for {
		select {
		case <-ctx.Done():
			return
		case <-a.stopCh:
			return
		case <-secTicker.C:
			a.runSecurityScan(ctx)
		case <-podTicker.C:
			a.runPodHealthScan(ctx)
		case <-anomalyTicker.C:
			a.runAnomalyDetection()
		case <-optTicker.C:
			a.runOptimizers()
		}
	}
}

// runSecurityScan triggers a security scan and bridges findings → Correlator.
func (a *Analyzer) runSecurityScan(ctx context.Context) {
	if a.getProfile() != types.ProfileLive || a.securityScanner == nil {
		return
	}
	a.securityScanner.RunScan(ctx)

	// Snapshot findings once under lock, then release before doing work.
	a.securityScanner.mu.RLock()
	findings := make([]*SecFinding, 0, len(a.securityScanner.findings))
	for _, f := range a.securityScanner.findings {
		findings = append(findings, f)
	}
	a.securityScanner.mu.RUnlock()

	// Export vulnerability + CIS failure counts for the cluster-intel dashboard.
	a.setSecurityMetrics(findings)

	// Bridge findings to Correlator for incident creation.
	if a.correlator == nil {
		return
	}
	for _, f := range findings {
		a.correlator.IngestSignal(Signal{
			ID:        fmt.Sprintf("sec-%d", f.ID),
			Timestamp: f.DetectedAt,
			Source:    "security",
			Severity:  f.Severity,
			Namespace: extractNamespace(f.Affected),
			Kind:      f.Category,
			Title:     f.Title,
			Details:   f.Description,
		})
	}
}

// runPodHealthScan triggers a pod health scan and bridges issues → Correlator + ErrorAggregator.
func (a *Analyzer) runPodHealthScan(ctx context.Context) {
	if a.getProfile() != types.ProfileLive || a.podHealthScanner == nil {
		return
	}
	a.podHealthScanner.Scan(ctx)

	a.podHealthScanner.mu.RLock()
	report := a.podHealthScanner.report
	a.podHealthScanner.mu.RUnlock()
	if report == nil {
		return
	}

	// Export pod health counts as gauges for the cluster-intel dashboard.
	a.setPodHealthMetrics(report)

	for _, cat := range report.Categories {
		if len(cat.Pods) == 0 {
			continue
		}
		severity := "medium"
		kind := cat.Name
		if kind == "crashloop" || kind == "oomkilled" {
			severity = "high"
		}
		for _, pod := range cat.Pods {
			// Bridge to Correlator
			if a.correlator != nil {
				a.correlator.IngestSignal(Signal{
					ID:        fmt.Sprintf("pod-%s-%s-%s", kind, pod.Namespace, pod.Name),
					Timestamp: time.Now(),
					Source:    "k8s",
					Severity:  severity,
					Service:   pod.Name,
					Namespace: pod.Namespace,
					Pod:       pod.Name,
					Kind:      kind,
					Title:     fmt.Sprintf("%s: %s/%s", cat.Name, pod.Namespace, pod.Name),
					Details:   pod.Reason + ": " + pod.Message,
				})
			}
			// Bridge to ErrorAggregator
			if a.errorAggregator != nil {
				a.errorAggregator.Ingest(IngestEvent{
					Timestamp:   time.Now(),
					Namespace:   pod.Namespace,
					Pod:         pod.Name,
					Service:     pod.Name,
					Level:       "error",
					Message:     pod.Message,
					Reason:      kind,
					Fingerprint: fmt.Sprintf("%s/%s/%s", kind, pod.Namespace, pod.Name),
				})
			}
		}
	}
}

// runIngressScan triggers an Ingress resource scan.
func (a *Analyzer) runIngressScan(ctx context.Context) {
	if a.getProfile() != types.ProfileLive || a.ingressScanner == nil {
		return
	}
	a.ingressScanner.Scan(ctx)
}

// runAnomalyDetection triggers anomaly detection and bridges detections → Correlator.
func (a *Analyzer) runAnomalyDetection() {
	if a.getProfile() != types.ProfileLive || a.anomalyDetector == nil {
		return
	}
	a.anomalyDetector.RunDetection()

	if a.correlator == nil {
		return
	}
	a.anomalyDetector.mu.RLock()
	anomalies := make([]*Anomaly, 0, len(a.anomalyDetector.anomalies))
	for _, an := range a.anomalyDetector.anomalies {
		if an.Status == "active" {
			anomalies = append(anomalies, an)
		}
	}
	a.anomalyDetector.mu.RUnlock()
	for _, anomaly := range anomalies {
		kind := "spike"
		if anomaly.Score < 0 {
			kind = "drop"
		}
		a.correlator.IngestSignal(Signal{
			ID:        fmt.Sprintf("anomaly-%d", anomaly.ID),
			Timestamp: anomaly.DetectedAt,
			Source:    "anomaly",
			Severity:  anomaly.Severity,
			Service:   anomaly.Service,
			Namespace: anomaly.Namespace,
			Kind:      kind,
			Title:     fmt.Sprintf("Anomaly: %s %s (z=%.1f)", anomaly.Metric, kind, anomaly.Score),
			Details:   fmt.Sprintf("expected=%.2f observed=%.2f", anomaly.Expected, anomaly.Observed),
		})
	}
}

// runOptimizers triggers all optimizer runs.
func (a *Analyzer) runOptimizers() {
	if a.getProfile() != types.ProfileLive || a.optimizerRegistry == nil {
		return
	}
	a.optimizerRegistry.RunAll()

	// Export rightsizing categories for the cluster-intel dashboard.
	a.setResourceCategoryMetrics(a.optimizerRegistry.CategoryCounts())
}

// extractNamespace tries to pull a namespace from affected resource strings
// like "kube-system/pod-name". Returns empty string if none found.
func extractNamespace(resources []string) string {
	for _, r := range resources {
		if i := strings.Index(r, "/"); i > 0 {
			return r[:i]
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Error event ingestion from collector telemetry
// ---------------------------------------------------------------------------

// ingestWarningEventsAsErrors feeds the ErrorAggregator from K8s warning
// events that the collector already captures. This populates the Errors page
// without requiring NATS or collector-podlogs.
func (a *Analyzer) ingestWarningEventsAsErrors(events []types.TelemetryEvent) {
	if a.errorAggregator == nil {
		return
	}
	for _, evt := range events {
		if evt.Type != "Warning" {
			continue
		}
		sourceID := evt.ID
		if sourceID != "" {
			sourceID = sourceID + "|" + evt.Timestamp.UTC().Format(time.RFC3339Nano)
		} else {
			sourceID = fmt.Sprintf("%s/%s/%s/%s/%s",
				evt.Reason, evt.InvolvedObject.Namespace, evt.InvolvedObject.Name,
				evt.Timestamp.UTC().Format(time.RFC3339Nano), evt.Message)
		}
		a.errorAggregator.Ingest(IngestEvent{
			Timestamp:   evt.Timestamp,
			Namespace:   evt.InvolvedObject.Namespace,
			Pod:         evt.InvolvedObject.Name,
			Service:     evt.InvolvedObject.Name,
			Level:       "warn",
			Message:     evt.Message,
			Reason:      evt.Reason,
			Fingerprint: fmt.Sprintf("%s/%s/%s", evt.Reason, evt.InvolvedObject.Namespace, evt.InvolvedObject.Name),
			SourceID:    sourceID,
		})
	}
}

// runAnalysis performs a full cluster analysis. It is a no-op when the
// profile is set to "mock" — in that case the mockSource goroutine is the
// one producing reports and we don't want to poison latestReport with real
// (or partial) data.
func (a *Analyzer) runAnalysis(ctx context.Context) {
	if a.getProfile() == types.ProfileMock {
		return
	}
	if !a.analysisRunning.CompareAndSwap(false, true) {
		log.Debug().Msg("Analysis already running; skipping overlapping cycle")
		return
	}
	defer a.analysisRunning.Store(false)

	start := time.Now()
	a.analysisRuns.Inc()

	log.Info().Msg("Starting cluster analysis")

	// Fetch telemetry from collector
	events, err := a.fetchEvents(ctx)
	if err != nil {
		log.Error().Err(err).Msg("Failed to fetch events")
		a.analysisErrors.Inc()
		a.recordCollectorError(err)
		a.recordAnalysisOutcome(err)
		// Publish a diagnostic report so the dashboard can render the error.
		a.publishReport(a.buildDiagnosticReport())
		return
	}

	metrics, err := a.fetchMetrics(ctx)
	if err != nil {
		log.Error().Err(err).Msg("Failed to fetch metrics")
		a.analysisErrors.Inc()
		a.recordCollectorError(err)
		a.recordAnalysisOutcome(err)
		a.publishReport(a.buildDiagnosticReport())
		return
	}

	// Both collector calls succeeded.
	a.recordCollectorSuccess()

	// Publish a preliminary report built purely from collector telemetry
	// and the deterministic rule-based scoring engine immediately after the
	// (fast) events+metrics fetch — BEFORE the correlated-events fetch and
	// the (potentially slow or unavailable) LLM call below. The cluster
	// summary (node/pod/namespace counts) and rule scores do not depend on
	// the LLM or correlated events, so blocking their publication on those
	// meant the dashboard showed empty data (totalNodes:0, scores:null) for
	// minutes — or indefinitely when the LLM was saturated/timing out.
	// Publishing here guarantees real cluster data appears within seconds of
	// a successful collector fetch; the LLM enrichment below republishes an
	// augmented report when/if it returns.
	prelim := a.buildHealthReport(events, metrics, nil)
	prelim.Status = a.buildReportStatus(prelim.Scores != nil)
	a.recordAnalysisOutcome(nil)
	a.publishPreliminaryReport(prelim)

	// Feed warning events into the ErrorAggregator so the Errors page shows
	// K8s-native error patterns (CrashLoopBackOff, OOMKilled, etc.) without
	// needing NATS or collector-podlogs.
	a.ingestWarningEventsAsErrors(events)

	log.Info().Int("events", len(events)).Int("metrics", len(metrics)).Msg("Fetched telemetry")

	correlatedEvents, err := a.fetchCorrelatedEvents(ctx)
	if err != nil {
		log.Error().Err(err).Msg("Failed to fetch correlated events")
	}

	// Build analysis context - limit data so the prompt fits small LLM
	// context windows (e.g. llama.cpp defaults to 4k tokens). The caps are
	// env-tunable: bigger models can raise them for richer analysis.
	//
	// Defaults (5 / 10 / 3) produce prompts well under 4k tokens which is
	// the typical minimum for self-hosted backends. For OpenAI-class models
	// you can reasonably set LLM_MAX_EVENTS=50, LLM_MAX_METRICS=100,
	// LLM_MAX_CORRELATED=20.
	maxEvents := getEnvIntOrDefault("LLM_MAX_EVENTS", 5)
	maxMetrics := getEnvIntOrDefault("LLM_MAX_METRICS", 10)
	maxCorrelated := getEnvIntOrDefault("LLM_MAX_CORRELATED", 3)

	warningEvents := filterWarningEvents(events)
	if len(warningEvents) > maxEvents {
		warningEvents = warningEvents[len(warningEvents)-maxEvents:]
	}
	limitedMetrics := metrics
	if len(limitedMetrics) > maxMetrics {
		limitedMetrics = limitedMetrics[len(limitedMetrics)-maxMetrics:]
	}
	limitedCorrelated := correlatedEvents
	if len(limitedCorrelated) > maxCorrelated {
		limitedCorrelated = limitedCorrelated[len(limitedCorrelated)-maxCorrelated:]
	}
	// Each correlated event carries up to 50 pod log lines. Trim them to
	// keep the prompt small — small-context backends can't afford the full
	// tail. LLM_MAX_LOG_LINES=0 disables log lines entirely.
	maxLogLines := getEnvIntOrDefault("LLM_MAX_LOG_LINES", 10)
	if maxLogLines >= 0 {
		trimmed := make([]types.CorrelatedEvidence, len(limitedCorrelated))
		for i, ev := range limitedCorrelated {
			trimmed[i] = ev
			if len(ev.LogLines) > maxLogLines {
				trimmed[i].LogLines = ev.LogLines[len(ev.LogLines)-maxLogLines:]
			}
		}
		limitedCorrelated = trimmed
	}

	analysisCtx := map[string]any{
		"ClusterID":        a.config.ClusterID,
		"Timestamp":        time.Now().Format(time.RFC3339),
		"Events":           warningEvents,
		"Metrics":          limitedMetrics,
		"CorrelatedEvents": limitedCorrelated,
	}

	// Run LLM analysis
	llmResponse, llmErr := a.runLLMAnalysis(ctx, "rca", analysisCtx)
	if llmErr != nil {
		log.Error().Err(llmErr).Msg("Failed to run LLM analysis")
		a.analysisErrors.Inc()
		a.recordLLMError(llmErr)
		// Continue with basic analysis — scores will be nil.
	} else {
		a.recordLLMSuccess()
	}

	// Build health report. When llmResponse is nil, scores will be nil and
	// the dashboard will render a diagnostic panel instead of fake numbers.
	report := a.buildHealthReport(events, metrics, llmResponse)
	report.Status = a.buildReportStatus(report.Scores != nil)

	// Store report and compute trends only when both reports have scores.
	a.reportMu.Lock()
	if a.latestReport != nil && a.latestReport.Scores != nil && report.Scores != nil {
		a.previousReport = a.latestReport
		report.Trends = types.HealthTrends{
			Overall:      report.Scores.Overall - a.previousReport.Scores.Overall,
			Reliability:  report.Scores.Reliability - a.previousReport.Scores.Reliability,
			Security:     report.Scores.Security - a.previousReport.Scores.Security,
			Cost:         report.Scores.Cost - a.previousReport.Scores.Cost,
			Architecture: report.Scores.Architecture - a.previousReport.Scores.Architecture,
		}
	} else {
		if a.latestReport != nil {
			a.previousReport = a.latestReport
		}
		report.Trends = types.HealthTrends{}
	}

	a.latestReport = report
	a.reportHistory = append(a.reportHistory, report)
	if len(a.reportHistory) > 100 {
		a.reportHistory = a.reportHistory[1:] // keep last 100
	}
	a.reportMu.Unlock()

	// Update metrics — set every dimension so the dashboard gauges
	// (cluster_intel_health_score{type="reliability"} etc.) resolve.
	if report.Scores != nil {
		a.healthScore.WithLabelValues("overall").Set(float64(report.Scores.Overall))
		a.healthScore.WithLabelValues("reliability").Set(float64(report.Scores.Reliability))
		a.healthScore.WithLabelValues("security").Set(float64(report.Scores.Security))
		a.healthScore.WithLabelValues("cost").Set(float64(report.Scores.Cost))
		a.healthScore.WithLabelValues("architecture").Set(float64(report.Scores.Architecture))
	}
	a.analysisDuration.Observe(time.Since(start).Seconds())

	a.recordAnalysisOutcome(llmErr)

	logEvent := log.Info()
	if report.Scores != nil {
		logEvent = logEvent.Int("healthScore", report.Scores.Overall)
	} else {
		logEvent = logEvent.Str("healthScore", "unavailable")
	}
	logEvent.
		Int("issues", len(report.TopIssues)).
		Int("recommendations", len(report.Recommendations)).
		Dur("duration", time.Since(start)).
		Msg("Analysis complete")

	// Broadcast to SSE clients
	a.broadcastReport(report)
}

// broadcastReport sends a report to all SSE subscribers. Used by both the
// live analysis loop and the mock source.
func (a *Analyzer) broadcastReport(report *types.ClusterHealthReport) {
	a.subMu.RLock()
	defer a.subMu.RUnlock()
	for ch := range a.subscribers {
		select {
		case ch <- report:
		default:
			// Client slow, drop the report
		}
	}
}

// publishPreliminaryReport broadcasts a telemetry-only report for cold-start
// responsiveness without adding it to reportHistory or overwriting a completed
// latestReport (which would cause same-cycle trend comparisons).
func (a *Analyzer) publishPreliminaryReport(report *types.ClusterHealthReport) {
	a.reportMu.Lock()
	if a.latestReport == nil {
		a.latestReport = report
	}
	a.reportMu.Unlock()
	a.ready.Store(true)
	a.broadcastReport(report)
}

// publishReport stores a report as the latest report, appends to history,
// and broadcasts. Used when a collector failure means we want to surface a
// diagnostic-only report to connected clients.
func (a *Analyzer) publishReport(report *types.ClusterHealthReport) {
	a.reportMu.Lock()
	if a.latestReport != nil {
		a.previousReport = a.latestReport
	}
	a.latestReport = report
	a.reportHistory = append(a.reportHistory, report)
	if len(a.reportHistory) > 100 {
		a.reportHistory = a.reportHistory[1:]
	}
	a.reportMu.Unlock()
	a.ready.Store(true)
	a.broadcastReport(report)
}

// buildDiagnosticReport produces a minimal report containing only status
// information. It's used when the collector is unreachable (so we can't
// build a real report) but we still want the dashboard to show diagnostics.
func (a *Analyzer) buildDiagnosticReport() *types.ClusterHealthReport {
	return &types.ClusterHealthReport{
		ClusterID:        a.config.ClusterID,
		Timestamp:        time.Now(),
		Scores:           nil,
		Summary:          types.ClusterSummary{Namespaces: make(map[string]*types.NamespaceStats)},
		TopIssues:        []types.Issue{},
		Recommendations:  []types.Recommendation{},
		SecurityFindings: []types.SecurityFinding{},
		Status:           a.buildReportStatus(false),
	}
}

// handleReadyz reports readiness: 503 until the analyzer has published its
// first report (live analysis or mock generation), 200 monotonically after.
// The chart's readinessProbe points here; liveness stays on /healthz.
func (a *Analyzer) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if !a.ready.Load() {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "starting"})
		return
	}
	writeJSON(w, map[string]string{"status": "ready"})
}

// subscribe creates a new channel for SSE
func (a *Analyzer) subscribe() chan *types.ClusterHealthReport {
	ch := make(chan *types.ClusterHealthReport, 1)
	a.subMu.Lock()
	a.subscribers[ch] = struct{}{}
	a.subMu.Unlock()
	return ch
}

// unsubscribe removes a channel
func (a *Analyzer) unsubscribe(ch chan *types.ClusterHealthReport) {
	a.subMu.Lock()
	delete(a.subscribers, ch)
	a.subMu.Unlock()
	close(ch)
}

// fetchEvents fetches events from the collector
func (a *Analyzer) fetchEvents(ctx context.Context) ([]types.TelemetryEvent, error) {
	// In mock profile, the dashboard expects the events APIs to work even
	// without a running collector. Return deterministic synthetic events.
	if a.getProfile() == types.ProfileMock {
		return a.mockTelemetryEvents(), nil
	}
	collectorURL := a.getCollectorURL()
	if strings.TrimSpace(collectorURL) == "" {
		return nil, fmt.Errorf("COLLECTOR_URL is not set (required for live profile)")
	}

	req, err := http.NewRequestWithContext(ctx, "GET", collectorURL+"/api/v1/events", nil)
	if err != nil {
		return nil, err
	}

	resp, err := a.httpClient.Do(req)
	if err != nil {
		// Surface the failure — runAnalysis records collector diagnostics
		// and publishes a diagnostic report. A synthetic fallback here
		// would score fabricated telemetry as real cluster state in live
		// mode (review 2026-08-23, finding C1).
		return nil, fmt.Errorf("collector unreachable at %s: %w", collectorURL, err)
	}
	defer resp.Body.Close()

	var events []types.TelemetryEvent
	if err := json.NewDecoder(resp.Body).Decode(&events); err != nil {
		return nil, err
	}

	return events, nil
}

// fetchCorrelatedEvents fetches correlated events from the collector
func (a *Analyzer) fetchCorrelatedEvents(ctx context.Context) ([]types.CorrelatedEvidence, error) {
	if a.getProfile() == types.ProfileMock {
		events := a.mockTelemetryEvents()
		out := make([]types.CorrelatedEvidence, 0, len(events))
		for _, e := range events {
			out = append(out, types.CorrelatedEvidence{
				Event: e,
				Metrics: map[string][]types.DataPoint{
					"cpu": {
						{Timestamp: e.Timestamp.Add(-5 * time.Minute), Value: 0.2},
						{Timestamp: e.Timestamp, Value: 0.85},
					},
				},
				LogLines:    []string{"mock: correlated evidence not available in demo mode"},
				RelatedPods: []string{e.InvolvedObject.Namespace + "/" + e.InvolvedObject.Name},
			})
		}
		return out, nil
	}
	collectorURL := a.getCollectorURL()
	if strings.TrimSpace(collectorURL) == "" {
		return nil, fmt.Errorf("COLLECTOR_URL is not set (required for live profile)")
	}

	req, err := http.NewRequestWithContext(ctx, "GET", collectorURL+"/api/v1/events/correlated", nil)
	if err != nil {
		return nil, err
	}

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var events []types.CorrelatedEvidence
	if err := json.NewDecoder(resp.Body).Decode(&events); err != nil {
		return nil, err
	}

	return events, nil
}

// fetchMetrics fetches metrics from the collector
func (a *Analyzer) fetchMetrics(ctx context.Context) ([]types.ResourceMetrics, error) {
	if a.getProfile() == types.ProfileMock {
		now := time.Now()
		return []types.ResourceMetrics{
			{
				Timestamp:    now,
				Cluster:      a.config.ClusterID,
				ResourceType: "node",
				Resource:     types.ResourceIdentifier{Name: "node-1"},
				Metrics: map[string]any{
					"cpu_usage":    0.62,
					"memory_usage": 0.71,
				},
			},
		}, nil
	}
	collectorURL := a.getCollectorURL()
	if strings.TrimSpace(collectorURL) == "" {
		return nil, fmt.Errorf("COLLECTOR_URL is not set (required for live profile)")
	}

	req, err := http.NewRequestWithContext(ctx, "GET", collectorURL+"/api/v1/metrics", nil)
	if err != nil {
		return nil, err
	}

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var metrics []types.ResourceMetrics
	if err := json.NewDecoder(resp.Body).Decode(&metrics); err != nil {
		return nil, err
	}

	return metrics, nil
}

func (a *Analyzer) mockTelemetryEvents() []types.TelemetryEvent {
	now := time.Now()
	events := []types.TelemetryEvent{
		{
			ID:        fmt.Sprintf("mock-evt-%d", now.Add(-25*time.Minute).Unix()),
			Timestamp: now.Add(-25 * time.Minute),
			Cluster:   a.config.ClusterID,
			Source:    "k8s",
			Type:      "Warning",
			Reason:    "CrashLoopBackOff",
			InvolvedObject: types.InvolvedObject{
				Kind:      "Pod",
				Namespace: "default",
				Name:      "api-gateway-x2k9m",
				UID:       "mock-uid-1",
			},
			Message:        "Back-off restarting failed container",
			Count:          7,
			FirstTimestamp: now.Add(-50 * time.Minute),
			LastTimestamp:  now.Add(-25 * time.Minute),
			Metadata:       map[string]any{"profile": "mock"},
		},
		{
			ID:        fmt.Sprintf("mock-evt-%d", now.Add(-12*time.Minute).Unix()),
			Timestamp: now.Add(-12 * time.Minute),
			Cluster:   a.config.ClusterID,
			Source:    "k8s",
			Type:      "Warning",
			Reason:    "FailedScheduling",
			InvolvedObject: types.InvolvedObject{
				Kind:      "Pod",
				Namespace: "default",
				Name:      "ml-trainer-batch",
				UID:       "mock-uid-2",
			},
			Message:        "0/4 nodes are available: 2 Insufficient cpu.",
			Count:          3,
			FirstTimestamp: now.Add(-20 * time.Minute),
			LastTimestamp:  now.Add(-12 * time.Minute),
			Metadata:       map[string]any{"profile": "mock"},
		},
		{
			ID:        fmt.Sprintf("mock-evt-%d", now.Add(-3*time.Minute).Unix()),
			Timestamp: now.Add(-3 * time.Minute),
			Cluster:   a.config.ClusterID,
			Source:    "k8s",
			Type:      "Normal",
			Reason:    "SuccessfulCreate",
			InvolvedObject: types.InvolvedObject{
				Kind:      "ReplicaSet",
				Namespace: "default",
				Name:      "api-gateway-6b7d9f7f6c",
				UID:       "mock-uid-3",
			},
			Message:        "Created pod: api-gateway-6b7d9f7f6c-abc12",
			Count:          1,
			FirstTimestamp: now.Add(-3 * time.Minute),
			LastTimestamp:  now.Add(-3 * time.Minute),
			Metadata:       map[string]any{"profile": "mock"},
		},
	}
	return events
}

func (a *Analyzer) checkDailyTokenBudget() error {
	a.configMu.RLock()
	budget := a.config.DailyTokenBudget
	a.configMu.RUnlock()
	if budget <= 0 {
		return nil
	}
	today := time.Now().UTC().Format("2006-01-02")
	a.dailyTokensMu.Lock()
	defer a.dailyTokensMu.Unlock()
	if a.dailyTokensDay != today {
		a.dailyTokensDay = today
		a.dailyTokensUsed = 0
	}
	if a.dailyTokensUsed >= int64(budget) {
		return fmt.Errorf("daily LLM token budget exceeded (%d/%d)", a.dailyTokensUsed, budget)
	}
	return nil
}

func (a *Analyzer) recordDailyTokens(tokens int) {
	if tokens <= 0 {
		return
	}
	today := time.Now().UTC().Format("2006-01-02")
	a.dailyTokensMu.Lock()
	defer a.dailyTokensMu.Unlock()
	if a.dailyTokensDay != today {
		a.dailyTokensDay = today
		a.dailyTokensUsed = 0
	}
	a.dailyTokensUsed += int64(tokens)
}

// runLLMAnalysis executes LLM analysis with the given template
func (a *Analyzer) runLLMAnalysis(ctx context.Context, templateName string, data map[string]any) (map[string]any, error) {
	if err := a.checkDailyTokenBudget(); err != nil {
		return nil, err
	}
	tmpl, ok := a.promptTemplates[templateName]
	if !ok {
		return nil, fmt.Errorf("template %s not found", templateName)
	}

	// Render prompt
	var promptBuf bytes.Buffer
	if err := tmpl.Execute(&promptBuf, data); err != nil {
		return nil, fmt.Errorf("failed to render prompt: %w", err)
	}

	prompt := promptBuf.String()
	log.Debug().Str("template", templateName).Int("promptLen", len(prompt)).Msg("Generated prompt")

	// Build LLM request
	llmReq := types.LLMRequest{
		Model: a.config.LLMModel,
		Messages: []types.LLMMessage{
			{
				Role:    "system",
				Content: "You are a Kubernetes cluster analysis expert. Always respond with valid JSON only.",
			},
			{
				Role:    "user",
				Content: prompt,
			},
		},
		MaxTokens:   a.config.MaxTokens,
		Temperature: a.config.Temperature,
	}

	// Send request to LLM
	reqBody, err := json.Marshal(llmReq)
	if err != nil {
		return nil, err
	}

	endpoint := a.getLLMEndpoint()
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint+"/chat/completions", bytes.NewReader(reqBody))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")
	if a.config.LLMAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+a.config.LLMAPIKey)
	}

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("LLM request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("LLM returned status %d: %s", resp.StatusCode, string(body))
	}

	var llmResp types.LLMResponse
	if err := json.NewDecoder(resp.Body).Decode(&llmResp); err != nil {
		return nil, fmt.Errorf("failed to decode LLM response: %w", err)
	}

	// Update token usage
	a.llmTokensUsed.Add(float64(llmResp.Usage.TotalTokens))
	a.recordDailyTokens(llmResp.Usage.TotalTokens)

	// Parse response content
	if len(llmResp.Choices) == 0 {
		return nil, fmt.Errorf("no choices in LLM response")
	}

	content := llmResp.Choices[0].Message.Content

	// Extract JSON from response
	var result map[string]any
	if err := json.Unmarshal([]byte(content), &result); err != nil {
		// Try to extract JSON from markdown code block
		content = extractJSON(content)
		if err := json.Unmarshal([]byte(content), &result); err != nil {
			return nil, fmt.Errorf("failed to parse LLM JSON: %w", err)
		}
	}

	return result, nil
}

// extractJSON attempts to extract JSON from a string that may contain markdown
func extractJSON(s string) string {
	// Try to find JSON object
	start := -1
	end := -1
	depth := 0

	for i, c := range s {
		if c == '{' {
			if start == -1 {
				start = i
			}
			depth++
		} else if c == '}' {
			depth--
			if depth == 0 && start != -1 {
				end = i + 1
				break
			}
		}
	}

	if start != -1 && end != -1 {
		return s[start:end]
	}

	return s
}

// filterWarningEvents filters for warning events only
func filterWarningEvents(events []types.TelemetryEvent) []types.TelemetryEvent {
	var warnings []types.TelemetryEvent
	for _, e := range events {
		if e.Type == "Warning" {
			warnings = append(warnings, e)
		}
	}
	return warnings
}

// buildHealthReport constructs the health report from analysis results
func (a *Analyzer) buildHealthReport(events []types.TelemetryEvent, metrics []types.ResourceMetrics, llmResponse map[string]any) *types.ClusterHealthReport {
	// Scores intentionally start as nil. They are only populated when the
	// LLM returns a parsable healthScores block below. When the LLM is
	// unreachable (or its output is unparsable) the report is emitted with
	// scores == nil so the dashboard can render a diagnostic panel instead
	// of inventing numbers.
	report := &types.ClusterHealthReport{
		ClusterID: a.config.ClusterID,
		Timestamp: time.Now(),
		Scores:    nil,
		Summary: types.ClusterSummary{
			WarningEvents: len(filterWarningEvents(events)),
			Namespaces:    make(map[string]*types.NamespaceStats),
		},
		// Initialize as empty slices so JSON marshals to [] not null
		TopIssues:        []types.Issue{},
		Recommendations:  []types.Recommendation{},
		SecurityFindings: []types.SecurityFinding{},
	}

	// Pre-aggregate namespace warnings
	for _, e := range filterWarningEvents(events) {
		ns := e.InvolvedObject.Namespace
		if ns != "" {
			if report.Summary.Namespaces[ns] == nil {
				report.Summary.Namespaces[ns] = &types.NamespaceStats{}
			}
			report.Summary.Namespaces[ns].Warnings++
		}
	}

	// Aggregate resource utilization from the LATEST metric per unique
	// resource. The ring buffer contains multiple snapshots of the same
	// pod/node (one per scrape tick). We must deduplicate by resource key
	// and use the most recent entry, otherwise capacity/usage gets inflated
	// by the number of scrape cycles in the buffer.
	latestPods := make(map[string]types.ResourceMetrics)  // ns/name → latest
	latestNodes := make(map[string]types.ResourceMetrics) // name → latest
	latestPVCs := make(map[string]types.ResourceMetrics)  // ns/name → latest

	for _, m := range metrics {
		key := m.Resource.Namespace + "/" + m.Resource.Name
		switch m.ResourceType {
		case "pod":
			if existing, ok := latestPods[key]; !ok || m.Timestamp.After(existing.Timestamp) {
				latestPods[key] = m
			}
		case "node":
			key = m.Resource.Name
			if existing, ok := latestNodes[key]; !ok || m.Timestamp.After(existing.Timestamp) {
				latestNodes[key] = m
			}
		case "pvc":
			if existing, ok := latestPVCs[key]; !ok || m.Timestamp.After(existing.Timestamp) {
				latestPVCs[key] = m
			}
		}
	}

	var cpuUsed, cpuReq, cpuCap float64
	var memUsed, memReq, memCap float64
	var storageUsed, storageCap float64

	for key, m := range latestPods {
		ns := m.Resource.Namespace
		_ = key

		if report.Summary.Namespaces[ns] == nil {
			report.Summary.Namespaces[ns] = &types.NamespaceStats{}
		}
		report.Summary.Namespaces[ns].PodCount++

		if v, ok := m.Metrics["cpu_millicores"].(float64); ok {
			cpuUsed += v / 1000.0
			report.Summary.Namespaces[ns].CPUUsed += v / 1000.0
		}
		if v, ok := m.Metrics["memory_bytes"].(float64); ok {
			memGi := v / (1024 * 1024 * 1024)
			memUsed += memGi
			report.Summary.Namespaces[ns].MemoryUsed += memGi
		}
		if v, ok := m.Metrics["cpu_requested_millicores"].(float64); ok {
			cpuReq += v / 1000.0
		}
		if v, ok := m.Metrics["memory_requested_bytes"].(float64); ok {
			memReq += v / (1024 * 1024 * 1024)
		}
	}

	for _, m := range latestNodes {
		if v, ok := m.Metrics["cpu_capacity_millicores"].(float64); ok {
			cpuCap += v / 1000.0
		}
		if v, ok := m.Metrics["memory_capacity_bytes"].(float64); ok {
			memCap += v / (1024 * 1024 * 1024)
		}
	}

	for _, m := range latestPVCs {
		if v, ok := m.Metrics["capacity_bytes"].(float64); ok {
			storageCap += v / (1024 * 1024 * 1024 * 1024)
		}
		if v, ok := m.Metrics["used_bytes"].(float64); ok {
			storageUsed += v / (1024 * 1024 * 1024 * 1024)
		}
	}

	report.ResourceUtilization = types.ResourceUtilization{
		CPU: types.ResourceUsage{
			Used:      cpuUsed,
			Requested: cpuReq,
			Capacity:  cpuCap,
			Unit:      "cores",
		},
		Memory: types.ResourceUsage{
			Used:      memUsed,
			Requested: memReq,
			Capacity:  memCap,
			Unit:      "Gi",
		},
		Storage: types.ResourceUsage{
			Used:      storageUsed,
			Requested: storageCap, // typically same or just track capacity
			Capacity:  storageCap,
			Unit:      "Ti",
		},
	}

	// ================================================================
	// SCORE CALCULATION: Rule-based engine blended with LLM (60/40).
	// The rule engine uses data from the v7 scanners (security, pod
	// health, optimizer, anomaly, correlator). The LLM provides an
	// independent assessment. Blending makes scores deterministic and
	// auditable while still benefiting from AI insights.
	// ================================================================

	// 1. Run rule-based scoring engine
	scoreInput := a.BuildScoreInput()
	ruleRel, ruleSec, ruleCost, ruleArch := CalculateScores(scoreInput)

	// Cache per-dimension results for drill-down endpoints. These
	// preserve the untruncated AllResources list that the wire-level
	// response trims to 10.
	a.reportMu.Lock()
	a.lastReliability = ruleRel
	a.lastSecurity = ruleSec
	a.lastCost = ruleCost
	a.lastArchitecture = ruleArch
	a.reportMu.Unlock()

	// 2. Extract LLM scores (if available)
	var llmRel, llmSec, llmCost, llmArch *int
	if llmResponse != nil {
		if rawScores, ok := llmResponse["healthScores"].(map[string]any); ok {
			if v, ok := rawScores["reliability"].(float64); ok {
				iv := int(v)
				llmRel = &iv
			}
			if v, ok := rawScores["security"].(float64); ok {
				iv := int(v)
				llmSec = &iv
			}
			if v, ok := rawScores["cost"].(float64); ok {
				iv := int(v)
				llmCost = &iv
			}
			if v, ok := rawScores["architecture"].(float64); ok {
				iv := int(v)
				llmArch = &iv
			}
		}
	}

	// 3. Blend: 60% rule-based + 40% LLM (or 100% rule if no LLM)
	scores := &types.HealthScores{
		Reliability:  BlendWithLLM(ruleRel, llmRel),
		Security:     BlendWithLLM(ruleSec, llmSec),
		Cost:         BlendWithLLM(ruleCost, llmCost),
		Architecture: BlendWithLLM(ruleArch, llmArch),
	}
	scores.Overall = types.CalculateOverallScore(*scores)
	report.Scores = scores

	// Scores are ALWAYS available now — rule engine doesn't need LLM.
	// The dashboard will never see scores=nil in live mode.

	if llmResponse != nil {

		// Extract issues
		if issues, ok := llmResponse["issues"].([]any); ok {
			for i, issue := range issues {
				if issueMap, ok := issue.(map[string]any); ok {
					report.TopIssues = append(report.TopIssues, types.Issue{
						ID:          fmt.Sprintf("issue-%d", i),
						Severity:    getString(issueMap, "severity", "medium"),
						Category:    getString(issueMap, "category", "reliability"),
						Title:       getString(issueMap, "title", "Unknown Issue"),
						Description: getString(issueMap, "description", ""),
						RootCause:   getString(issueMap, "rootCause", ""),
						Confidence:  getFloat(issueMap, "confidence", 0.5),
						Timestamp:   time.Now(),
					})
				}
			}
		}

		// Extract recommendations (do not aggregate unverified LLM estimatedSavings
		// into report.EstimatedSavings — only price-backed optimizer calculations
		// should produce USD totals; see DEV-06).
		if recs, ok := llmResponse["recommendations"].([]any); ok {
			for i, rec := range recs {
				if recMap, ok := rec.(map[string]any); ok {
					recOut := types.Recommendation{
						ID:          fmt.Sprintf("rec-%d", i),
						Category:    getString(recMap, "category", "reliability"),
						Title:       getString(recMap, "title", "Recommendation"),
						Description: getString(recMap, "description", ""),
						Severity:    mapPriorityToSeverity(getFloat(recMap, "priority", 5)),
						Confidence:  0.8,
						Timestamp:   time.Now(),
						Impact: types.RecommendationImpact{
							Effort:    getString(recMap, "effort", "medium"),
							RiskLevel: getString(recMap, "risk", "low"),
						},
					}
					report.Recommendations = append(report.Recommendations, recOut)
				}
			}
		}
	}

	// Pod/node counts from deduplicated maps
	report.Summary.TotalPods = len(latestPods)
	report.Summary.TotalNodes = len(latestNodes)
	// TotalNamespaces reflects every namespace seen in the collector
	// telemetry (pods scraped + namespaces with warning events). It was
	// previously left at its zero value in live mode, so the dashboard
	// always showed totalNamespaces:0 even with a populated report.
	report.Summary.TotalNamespaces = len(report.Summary.Namespaces)
	// Compute HealthyPods from observed pod health scanner data when available,
	// falling back to counting distinct pods with warning events rather than
	// subtracting len(report.TopIssues) (LLM findings != unhealthy pods).
	unhealthyPods := 0
	var phReport *PodHealthReport
	if a.podHealthScanner != nil {
		a.podHealthScanner.mu.RLock()
		phReport = a.podHealthScanner.report
		a.podHealthScanner.mu.RUnlock()
	}
	if phReport != nil && phReport.TotalPods > 0 {
		report.Summary.HealthyPods = phReport.HealthyPods
		if report.Summary.HealthyPods > report.Summary.TotalPods {
			report.Summary.HealthyPods = report.Summary.TotalPods
		}
		if report.Summary.HealthyPods < 0 {
			report.Summary.HealthyPods = 0
		}
		unhealthyPods = report.Summary.TotalPods - report.Summary.HealthyPods
	} else {
		warnPods := make(map[string]struct{})
		for _, evt := range events {
			if evt.Type == "Warning" && evt.InvolvedObject.Kind == "Pod" {
				key := evt.InvolvedObject.Namespace + "/" + evt.InvolvedObject.Name
				if _, ok := latestPods[key]; ok {
					warnPods[key] = struct{}{}
				}
			}
		}
		unhealthyPods = len(warnPods)
		report.Summary.HealthyPods = report.Summary.TotalPods - unhealthyPods
		if report.Summary.HealthyPods < 0 {
			report.Summary.HealthyPods = 0
		}
	}
	report.Summary.UnhealthyPods = unhealthyPods

	return report
}

// Helper functions
func getString(m map[string]any, key, defaultVal string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return defaultVal
}

func getFloat(m map[string]any, key string, defaultVal float64) float64 {
	if v, ok := m[key].(float64); ok {
		return v
	}
	return defaultVal
}

func mapPriorityToSeverity(priority float64) string {
	if priority <= 2 {
		return "critical"
	} else if priority <= 4 {
		return "high"
	} else if priority <= 6 {
		return "medium"
	}
	return "low"
}

// serveMetrics starts the Prometheus metrics server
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
func (a *Analyzer) handleHealthReport(w http.ResponseWriter, r *http.Request) {
	a.reportMu.RLock()
	report := a.latestReport
	a.reportMu.RUnlock()

	if report == nil {
		report = a.buildDiagnosticReport()
	}
	report.Version = version

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(report)
}

// handleHealthStream handles Server-Sent Events for live reports
func (a *Analyzer) handleHealthStream(w http.ResponseWriter, r *http.Request) {
	// Let CORS middleware handle CORS if possible, but explicitly set SSE headers
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming unsupported!", http.StatusInternalServerError)
		return
	}

	// Send initial report immediately. If no real report exists yet, send
	// a synthetic diagnostic report so clients see the status block right
	// away instead of a blank screen.
	a.reportMu.RLock()
	initialReport := a.latestReport
	a.reportMu.RUnlock()
	if initialReport == nil {
		initialReport = a.buildDiagnosticReport()
	}
	data, _ := json.Marshal(initialReport)
	fmt.Fprintf(w, "data: %s\n\n", string(data))
	flusher.Flush()

	ch := a.subscribe()
	defer a.unsubscribe(ch)

	for {
		select {
		case <-r.Context().Done():
			return
		case <-a.stopCh:
			return
		case report := <-ch:
			data, err := json.Marshal(report)
			if err == nil {
				fmt.Fprintf(w, "data: %s\n\n", string(data))
				flusher.Flush()
			}
		}
	}
}

// severityForRule maps a rule name (and fall-back impact magnitude) to a
// severity bucket the UI uses for badge colouring.
func severityForRule(rule string, impact int) string {
	switch rule {
	case "CrashLoopBackOff pods", "OOMKilled pods", "Privileged containers",
		"Root containers", "Cluster-admin bindings", "Open incidents":
		return "high"
	case "Pending pods", "Evicted pods", "Host network/PID/IPC pods",
		"Secrets in env vars", "Namespaces without network policy",
		"Active anomalies", "Rightsizing opportunities",
		"Namespaces without ResourceQuota", "Namespaces without LimitRange",
		"Wildcard RBAC rules", "Missing securityContext",
		"Writable root filesystem", "Open error groups":
		return "medium"
	}
	if impact <= -20 {
		return "high"
	}
	return "medium"
}

// handleHealthBreakdown returns a per-dimension breakdown showing which
// scoring rules contribute to each dimension score. It serves directly
// from the cached ScoreResult fields so factor indices in the response
// match the indices used by the Level-3 drill-down endpoint
// (/api/v1/health/breakdown/{dimension}/{ruleIndex}).
func (a *Analyzer) handleHealthBreakdown(w http.ResponseWriter, r *http.Request) {
	type factor struct {
		Name      string   `json:"name"`
		Impact    int      `json:"impact"`
		Resources []string `json:"resources,omitempty"`
		Severity  string   `json:"severity,omitempty"`
	}
	type dimension struct {
		Score   int      `json:"score"`
		Factors []factor `json:"factors"`
	}
	type breakdown struct {
		Reliability  dimension `json:"reliability"`
		Security     dimension `json:"security"`
		Cost         dimension `json:"cost"`
		Architecture dimension `json:"architecture"`
	}

	a.reportMu.RLock()
	rel, sec, cost, arch := a.lastReliability, a.lastSecurity, a.lastCost, a.lastArchitecture
	var relScore, secScore, costScore, archScore int
	if a.latestReport != nil && a.latestReport.Scores != nil {
		relScore = a.latestReport.Scores.Reliability
		secScore = a.latestReport.Scores.Security
		costScore = a.latestReport.Scores.Cost
		archScore = a.latestReport.Scores.Architecture
	}
	a.reportMu.RUnlock()

	// toFactors turns a ScoreResult's Deductions into wire factors.
	// The index of each factor in the output matches the index of the
	// corresponding ScoreDeduction, which is what the Level-3 drill-down
	// endpoint keys on.
	toFactors := func(sr ScoreResult) []factor {
		out := make([]factor, 0, len(sr.Deductions))
		for _, d := range sr.Deductions {
			name := d.Rule
			if d.Count > 0 {
				name = fmt.Sprintf("%s (%d)", d.Rule, d.Count)
			}
			out = append(out, factor{
				Name:      name,
				Impact:    d.Impact,
				Resources: d.Resources,
				Severity:  severityForRule(d.Rule, d.Impact),
			})
		}
		return out
	}

	bd := breakdown{
		Reliability:  dimension{Score: relScore, Factors: toFactors(rel)},
		Security:     dimension{Score: secScore, Factors: toFactors(sec)},
		Cost:         dimension{Score: costScore, Factors: toFactors(cost)},
		Architecture: dimension{Score: archScore, Factors: toFactors(arch)},
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(bd)
}

// handleRuleBreakdown returns the full (untruncated) list of resources
// for a single scoring rule at Level 3 of the drill-down. For dynamic
// rules that have no AllResources slice (active anomalies, open
// incidents, open error groups) it queries the owning handler live so
// the UI still gets a meaningful list.
func (a *Analyzer) handleRuleBreakdown(w http.ResponseWriter, r *http.Request) {
	dimension := r.PathValue("dimension")
	ruleIdx, err := strconv.Atoi(r.PathValue("ruleIndex"))
	if err != nil || ruleIdx < 0 {
		http.Error(w, "invalid ruleIndex", http.StatusBadRequest)
		return
	}

	a.reportMu.RLock()
	var result ScoreResult
	switch dimension {
	case "reliability":
		result = a.lastReliability
	case "security":
		result = a.lastSecurity
	case "cost":
		result = a.lastCost
	case "architecture":
		result = a.lastArchitecture
	default:
		a.reportMu.RUnlock()
		http.Error(w, "invalid dimension", http.StatusBadRequest)
		return
	}
	// Distinguish "warming up" (no analysis has run yet) from "valid
	// dimension but invalid index" so the UI can show a meaningful hint.
	warmingUp := len(a.lastReliability.Deductions) == 0 &&
		len(a.lastSecurity.Deductions) == 0 &&
		len(a.lastCost.Deductions) == 0 &&
		len(a.lastArchitecture.Deductions) == 0
	a.reportMu.RUnlock()

	if warmingUp {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"error": "analyzer warming up"})
		return
	}
	if ruleIdx >= len(result.Deductions) {
		http.Error(w, "ruleIndex out of range", http.StatusNotFound)
		return
	}
	ded := result.Deductions[ruleIdx]

	perResourceImpact := ded.Impact
	if ded.Count > 0 {
		perResourceImpact = ded.Impact / ded.Count
	}

	var resources []types.BreakdownResource
	switch ded.Rule {
	case "Active anomalies":
		resources = a.liveAnomalyResources(perResourceImpact)
	case "Open incidents":
		resources = a.liveIncidentResources(perResourceImpact)
	case "Open error groups":
		resources = a.liveErrorGroupResources(perResourceImpact)
	default:
		for _, raw := range ded.AllResources {
			br := parseResourceIdentifier(raw, ded.Rule)
			br.Impact = perResourceImpact
			resources = append(resources, br)
		}
	}
	if resources == nil {
		resources = []types.BreakdownResource{}
	}

	writeJSON(w, types.RuleBreakdownResponse{
		Rule:        ded.Rule,
		Dimension:   dimension,
		TotalImpact: ded.Impact,
		Resources:   resources,
	})
}

// handleResourceImpact returns every scoring rule that a single
// resource contributes to, with static remediation hints. Used by the
// Level-4 Score Impact tab on a resource detail page.
func (a *Analyzer) handleResourceImpact(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("kind")
	namespace := r.URL.Query().Get("namespace")
	name := r.URL.Query().Get("name")
	if kind == "" || name == "" {
		http.Error(w, "kind and name are required", http.StatusBadRequest)
		return
	}

	needle := name
	if namespace != "" {
		needle = namespace + "/" + name
	}

	a.reportMu.RLock()
	dimResults := []struct {
		name string
		res  ScoreResult
	}{
		{"reliability", a.lastReliability},
		{"security", a.lastSecurity},
		{"cost", a.lastCost},
		{"architecture", a.lastArchitecture},
	}
	a.reportMu.RUnlock()

	rules := []types.ResourceImpactRule{}
	for _, d := range dimResults {
		for _, ded := range d.res.Deductions {
			if !ruleMatchesResource(ded, needle, name, kind, namespace, a) {
				continue
			}
			impact := ded.Impact
			if ded.Count > 0 {
				impact = ded.Impact / ded.Count
			}
			rules = append(rules, types.ResourceImpactRule{
				Dimension:   d.name,
				Rule:        ded.Rule,
				Impact:      impact,
				Remediation: remediationFor(ded.Rule),
			})
		}
	}

	writeJSON(w, types.ResourceImpactResponse{
		Kind:      kind,
		Namespace: namespace,
		Name:      name,
		Rules:     rules,
	})
}

// ruleMatchesResource returns true when the given deduction was
// triggered by the resource identified by (kind, namespace, name).
// Standard deductions store "ns/name" or bare names in AllResources;
// dynamic rules (anomalies/incidents/error groups) consult their
// owning handler.
func ruleMatchesResource(ded ScoreDeduction, nsName, name, kind, namespace string, a *Analyzer) bool {
	switch ded.Rule {
	case "Active anomalies":
		if a.anomalyDetector == nil {
			return false
		}
		a.anomalyDetector.mu.RLock()
		defer a.anomalyDetector.mu.RUnlock()
		for _, an := range a.anomalyDetector.anomalies {
			if an.Service == name && an.Namespace == namespace {
				return true
			}
		}
		return false
	case "Open incidents":
		if a.correlator == nil {
			return false
		}
		a.correlator.mu.RLock()
		defer a.correlator.mu.RUnlock()
		for _, inc := range a.correlator.incidents {
			if inc.Status != "open" && inc.Status != "investigating" {
				continue
			}
			for _, aff := range inc.Affected {
				if aff == nsName || aff == name {
					return true
				}
			}
		}
		return false
	case "Open error groups":
		if a.errorAggregator == nil {
			return false
		}
		a.errorAggregator.mu.RLock()
		defer a.errorAggregator.mu.RUnlock()
		for _, g := range a.errorAggregator.groups {
			if g.Status != "open" {
				continue
			}
			if g.Namespace == namespace && (g.Service == name || g.LastPod == name) {
				return true
			}
		}
		return false
	}
	_ = kind // kind is informational; AllResources already carries enough context
	for _, r := range ded.AllResources {
		if r == nsName || r == name {
			return true
		}
	}
	return false
}

// parseResourceIdentifier splits a "ns/name" or bare identifier from
// AllResources into a BreakdownResource, inferring Kind from the rule
// name so the UI can generate correct links.
func parseResourceIdentifier(s, rule string) types.BreakdownResource {
	kind := inferKindForRule(rule)
	ns, name := "", s
	if idx := strings.Index(s, "/"); idx > 0 {
		ns = s[:idx]
		name = s[idx+1:]
	}
	return types.BreakdownResource{Kind: kind, Namespace: ns, Name: name}
}

// inferKindForRule returns the K8s resource kind associated with a
// scoring rule name. Must stay in sync with scoring.go; any new rule
// that populates AllResources should add a case here.
func inferKindForRule(rule string) string {
	switch rule {
	case "CrashLoopBackOff pods", "OOMKilled pods", "Pending pods", "Evicted pods",
		"Privileged containers", "Root containers", "Host network/PID/IPC pods",
		"Secrets in env vars", "Rightsizing opportunities":
		return "Pod"
	case "Cluster-admin bindings":
		return "ClusterRoleBinding"
	case "Namespaces without network policy", "Namespaces without ResourceQuota",
		"Namespaces without LimitRange":
		return "Namespace"
	}
	return "Resource"
}

func (a *Analyzer) liveAnomalyResources(impact int) []types.BreakdownResource {
	if a.anomalyDetector == nil {
		return nil
	}
	a.anomalyDetector.mu.RLock()
	defer a.anomalyDetector.mu.RUnlock()
	out := make([]types.BreakdownResource, 0, len(a.anomalyDetector.anomalies))
	for _, an := range a.anomalyDetector.anomalies {
		out = append(out, types.BreakdownResource{
			Kind:      "Anomaly",
			Namespace: an.Namespace,
			Name:      an.Service,
			Status:    an.Severity,
			Impact:    impact,
			Detail:    fmt.Sprintf("%s z=%.2f", an.Metric, an.Score),
		})
	}
	return out
}

func (a *Analyzer) liveIncidentResources(impact int) []types.BreakdownResource {
	if a.correlator == nil {
		return nil
	}
	a.correlator.mu.RLock()
	defer a.correlator.mu.RUnlock()
	var out []types.BreakdownResource
	for _, inc := range a.correlator.incidents {
		if inc.Status != "open" && inc.Status != "investigating" {
			continue
		}
		out = append(out, types.BreakdownResource{
			Kind:   "Incident",
			Name:   strconv.FormatInt(inc.ID, 10),
			Status: inc.Severity,
			Impact: impact,
			Detail: inc.Summary,
		})
	}
	return out
}

func (a *Analyzer) liveErrorGroupResources(impact int) []types.BreakdownResource {
	if a.errorAggregator == nil {
		return nil
	}
	a.errorAggregator.mu.RLock()
	defer a.errorAggregator.mu.RUnlock()
	var out []types.BreakdownResource
	for _, g := range a.errorAggregator.groups {
		if g.Status != "open" {
			continue
		}
		out = append(out, types.BreakdownResource{
			Kind:      "ErrorGroup",
			Namespace: g.Namespace,
			Name:      g.Title,
			Status:    g.Level,
			Impact:    impact,
			Detail:    fmt.Sprintf("%s · %d occurrences", g.Service, g.Count),
		})
	}
	return out
}

// handleScores returns just the health scores. Returns null (JSON) when
// scores are unavailable so clients can discriminate unambiguously.
func (a *Analyzer) handleScores(w http.ResponseWriter, r *http.Request) {
	a.reportMu.RLock()
	report := a.latestReport
	a.reportMu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	if report == nil || report.Scores == nil {
		w.Write([]byte("null"))
		return
	}
	json.NewEncoder(w).Encode(report.Scores)
}

// handleRecommendations returns the recommendations. Returns [] when no
// report is available — the Summary/recommendations slice is a list, so
// "no data" and "empty list" are indistinguishable at this endpoint.
// Clients that need to know should consult /api/v1/status.
func (a *Analyzer) handleRecommendations(w http.ResponseWriter, r *http.Request) {
	a.reportMu.RLock()
	report := a.latestReport
	a.reportMu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	if report == nil {
		w.Write([]byte("[]"))
		return
	}
	json.NewEncoder(w).Encode(report.Recommendations)
}

// handleIssues returns the top issues. Same semantics as
// handleRecommendations — [] when no report.
func (a *Analyzer) handleIssues(w http.ResponseWriter, r *http.Request) {
	a.reportMu.RLock()
	report := a.latestReport
	a.reportMu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	if report == nil {
		w.Write([]byte("[]"))
		return
	}
	json.NewEncoder(w).Encode(report.TopIssues)
}

// handleErrorsAnalyze sends the top error groups to the LLM for analysis.
// The LLM returns a structured analysis per group which is stored in
// aiSummary and returned to the caller.
func (a *Analyzer) handleErrorsAnalyze(w http.ResponseWriter, r *http.Request) {
	if a.errorAggregator == nil {
		http.Error(w, "error aggregator not initialized", http.StatusServiceUnavailable)
		return
	}

	// Collect top error groups by count (limit kept small for fast LLM response)
	a.errorAggregator.mu.RLock()
	type kv struct {
		fp string
		g  *ErrorGroup
	}
	var sorted []kv
	for fp, g := range a.errorAggregator.groups {
		sorted = append(sorted, kv{fp, g})
	}
	a.errorAggregator.mu.RUnlock()

	sort.Slice(sorted, func(i, j int) bool { return sorted[i].g.Count > sorted[j].g.Count })
	if len(sorted) > 10 {
		maxAnalyze := getEnvIntOrDefault("LLM_MAX_ERROR_GROUPS", 5)
		if len(sorted) > maxAnalyze {
			sorted = sorted[:maxAnalyze]
		}
	}

	if len(sorted) == 0 {
		writeJSON(w, map[string]any{"analyzed": 0, "message": "No error groups to analyze"})
		return
	}

	// Build prompt
	var sb strings.Builder
	sb.WriteString("Analyze these Kubernetes cluster error groups. For each, provide:\n")
	sb.WriteString("1. Root cause analysis\n2. Impact assessment\n3. Recommended fix\n\n")
	for i, s := range sorted {
		sb.WriteString(fmt.Sprintf("Error %d: reason=%s service=%s namespace=%s count=%d\n",
			i+1, s.g.Reason, s.g.Service, s.g.Namespace, s.g.Count))
		sb.WriteString(fmt.Sprintf("  Title: %s\n", s.g.Title))
		if s.g.SampleMessage != "" {
			msg := s.g.SampleMessage
			if len(msg) > 200 {
				msg = msg[:200] + "..."
			}
			sb.WriteString(fmt.Sprintf("  Sample: %s\n", msg))
		}
		sb.WriteString("\n")
	}
	sb.WriteString("\nRespond with a JSON array where each element has: {\"index\": N, \"rootCause\": \"...\", \"impact\": \"...\", \"fix\": \"...\", \"severity\": \"critical|high|medium|low\"}\nOnly output valid JSON.")

	// Route through rcaEngine's LLMClient which handles both Ollama and OpenAI formats
	if a.rcaEngine == nil || a.rcaEngine.llmClient == nil {
		http.Error(w, "LLM not configured", http.StatusServiceUnavailable)
		return
	}

	llmMessages := []types.LLMMessage{
		{Role: "system", Content: "You are a Kubernetes SRE expert. Analyze error patterns and provide actionable root cause analysis. Always respond with valid JSON only."},
		{Role: "user", Content: sb.String()},
	}

	llmResult, err := a.rcaEngine.llmClient.Complete(r.Context(), "error-analysis", llmMessages)
	if err != nil {
		http.Error(w, "LLM request failed: "+err.Error(), http.StatusBadGateway)
		return
	}

	content := extractJSON(llmResult.Content)

	// Parse the array response
	var analyses []struct {
		Index     int    `json:"index"`
		RootCause string `json:"rootCause"`
		Impact    string `json:"impact"`
		Fix       string `json:"fix"`
		Severity  string `json:"severity"`
	}
	if err := json.Unmarshal([]byte(content), &analyses); err != nil {
		// Try wrapping in array if it's a single object
		var single struct {
			Index     int    `json:"index"`
			RootCause string `json:"rootCause"`
			Impact    string `json:"impact"`
			Fix       string `json:"fix"`
			Severity  string `json:"severity"`
		}
		if err2 := json.Unmarshal([]byte(content), &single); err2 == nil {
			analyses = append(analyses, single)
		} else {
			// Store raw response as summary for the first group
			if len(sorted) > 0 {
				a.errorAggregator.mu.Lock()
				sorted[0].g.AISummary = content
				a.errorAggregator.mu.Unlock()
			}
			writeJSON(w, map[string]any{
				"analyzed": 1,
				"raw":      content,
				"model":    a.config.LLMModel,
				"provider": a.config.LLMBackend,
			})
			return
		}
	}

	// Store analysis back on each error group
	a.errorAggregator.mu.Lock()
	for _, analysis := range analyses {
		idx := analysis.Index - 1
		if idx >= 0 && idx < len(sorted) {
			sorted[idx].g.AISummary = fmt.Sprintf("**Root Cause**: %s\n\n**Impact**: %s\n\n**Fix**: %s",
				analysis.RootCause, analysis.Impact, analysis.Fix)
		}
	}
	a.errorAggregator.mu.Unlock()

	writeJSON(w, map[string]any{
		"analyzed": len(analyses),
		"model":    a.config.LLMModel,
		"provider": a.config.LLMBackend,
		"analyses": analyses,
	})
}

// handleProfile handles GET (return current profile) and POST (switch
// profile). POST body is {"profile":"live"|"mock"}.
func (a *Analyzer) handleProfile(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	switch r.Method {
	case http.MethodGet:
		json.NewEncoder(w).Encode(map[string]any{
			"profile":   a.getProfile(),
			"available": []string{types.ProfileLive, types.ProfileMock},
		})
	case http.MethodPost:
		var body struct {
			Profile string `json:"profile"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, fmt.Sprintf("invalid body: %v", err), http.StatusBadRequest)
			return
		}
		newProfile, err := a.setProfile(body.Profile)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"profile":   newProfile,
			"available": []string{types.ProfileLive, types.ProfileMock},
		})
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleStatus returns full diagnostics about the analyzer's current state:
// profile, collector reachability, LLM reachability, last analysis
// timestamp and error, and whether scores are currently present.
func (a *Analyzer) handleStatus(w http.ResponseWriter, r *http.Request) {
	a.reportMu.RLock()
	hasReport := a.latestReport != nil
	hasScores := hasReport && a.latestReport.Scores != nil
	a.reportMu.RUnlock()

	status := a.buildReportStatus(hasScores)
	a.unifiedDiagMu.RLock()
	diag := a.unifiedDiag
	a.unifiedDiagMu.RUnlock()
	resp := map[string]any{
		"status":    status,
		"hasReport": hasReport,
		"hasScores": hasScores,
		"version":   version,
		"config": map[string]any{
			"errors":   diag.Errors,
			"warnings": diag.Warnings,
		},
	}
	if a.rcaEngine != nil {
		used, budget := a.rcaEngine.TokenBudget()
		budgetPct := 0.0
		if budget > 0 {
			budgetPct = float64(used) / float64(budget) * 100
		}
		resp["llmTokenBudget"] = map[string]any{
			"used":      used,
			"budget":    budget,
			"budgetPct": budgetPct,
			"exhausted": budget > 0 && used >= budget,
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// handleTriggerAnalysis triggers an immediate analysis
func (a *Analyzer) handleTriggerAnalysis(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if a.analysisRunning.Load() {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]string{
			"status": "analysis already running",
		})
		return
	}

	go a.runAnalysis(context.Background())

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"status": "analysis triggered",
	})
}

// handleTimeline returns timeline events
func (a *Analyzer) handleTimeline(w http.ResponseWriter, r *http.Request) {
	var events []types.TelemetryEvent
	if a.getProfile() == types.ProfileMock {
		events = a.mockTelemetryEvents()
	} else {
		var err error
		events, err = a.fetchEvents(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}

	var timeline []types.TimelineEvent
	for _, e := range events {
		eventType := "info"
		if e.Type == "Warning" || e.Type == "Error" {
			if e.Reason == "CrashLoopBackOff" || e.Reason == "Failed" {
				eventType = "incident"
			} else {
				eventType = "warning"
			}
		} else if e.Type == "Normal" && e.Reason == "SuccessfulCreate" {
			eventType = "recovery"
		}

		timeline = append(timeline, types.TimelineEvent{
			ID:          e.ID,
			Type:        eventType,
			Title:       e.Reason,
			Description: e.Message,
			Timestamp:   e.Timestamp,
		})
	}

	// Sort by timestamp descending (newest first)
	sort.Slice(timeline, func(i, j int) bool {
		return timeline[i].Timestamp.After(timeline[j].Timestamp)
	})

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(timeline)
}

// handleCollector returns (GET) or updates (POST) the collector URL used in live mode.
// POST body is {"collectorUrl":"http://collector:8080"}.
func (a *Analyzer) handleCollector(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	switch r.Method {
	case http.MethodGet:
		json.NewEncoder(w).Encode(map[string]any{
			"collectorUrl": a.getCollectorURL(),
		})
	case http.MethodPost:
		var body struct {
			CollectorURL string `json:"collectorUrl"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, fmt.Sprintf("invalid body: %v", err), http.StatusBadRequest)
			return
		}
		a.setCollectorURL(body.CollectorURL)
		// Persist into runtime override layer (non-secret).
		a.persistOverridePatch(r.Context(), map[string]any{
			"analyzer": map[string]any{
				"collectorUrl": a.getCollectorURL(),
			},
		})
		json.NewEncoder(w).Encode(map[string]any{
			"collectorUrl": a.getCollectorURL(),
		})
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleConfig exposes the unified effective config and allows writing runtime
// overrides that persist via the configured ConfigStore.
//
// GET returns:
// - effective: the current effective unified config (base + override + env)
// - diagnostics: load/validation issues (non-fatal)
// - runtimeOverrideYaml: the persisted override layer
// - store: where overrides are persisted
//
// PUT accepts JSON:
// - {"overrideYaml":"..."}  (preferred; sparse YAML layer)
// - {"override":{...}}      (object is marshaled to YAML)
func (a *Analyzer) handleConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	readOverride := func() (string, bool, string, string) {
		if a.configStore == nil {
			return "", false, "", "no config store configured"
		}
		raw, found, err := a.configStore.Get(r.Context())
		if err != nil {
			return "", false, a.configStore.Location(), err.Error()
		}
		return raw, found, a.configStore.Location(), ""
	}

	switch r.Method {
	case http.MethodGet:
		overrideYaml, found, loc, storeErr := readOverride()
		a.unifiedDiagMu.RLock()
		cfg := a.unifiedCfg
		diag := a.unifiedDiag
		a.unifiedDiagMu.RUnlock()
		writeJSON(w, map[string]any{
			"effective":   cfg,
			"diagnostics": diag,
			"runtimeOverrideYaml": map[string]any{
				"found": found,
				"yaml":  overrideYaml,
			},
			"store": map[string]any{
				"location": loc,
				"error":    storeErr,
			},
		})
		return

	case http.MethodPut:
		var body struct {
			OverrideYAML string         `json:"overrideYaml"`
			Override     map[string]any `json:"override"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, fmt.Sprintf("invalid body: %v", err), http.StatusBadRequest)
			return
		}

		overrideYaml := strings.TrimSpace(body.OverrideYAML)
		if overrideYaml == "" && body.Override != nil {
			out, err := yaml.Marshal(body.Override)
			if err != nil {
				http.Error(w, fmt.Sprintf("failed to marshal override: %v", err), http.StatusBadRequest)
				return
			}
			overrideYaml = strings.TrimSpace(string(out))
		}
		if overrideYaml == "" {
			// Allow clearing the override layer.
			overrideYaml = ""
		}

		if a.configStore == nil {
			http.Error(w, "no config store configured", http.StatusServiceUnavailable)
			return
		}
		if err := a.configStore.Put(r.Context(), overrideYaml); err != nil {
			http.Error(w, fmt.Sprintf("failed to persist override: %v", err), http.StatusBadGateway)
			return
		}

		// Best-effort apply a few high-impact keys immediately so the UI can recover
		// without a restart. (Full reload comes from layered config on restart / mount refresh.)
		a.applyRuntimeOverrideBestEffort(overrideYaml)

		// Refresh unified config cache/diagnostics from layered loader (relaxed).
		basePath, overridePath := ucconfig.ResolvePathsFromEnv("/etc/hetu/config.yaml", "/etc/hetu/runtime.yaml")
		ucfg, udiag := ucconfig.LoadLayeredRelaxed(basePath, overridePath)
		a.unifiedDiagMu.Lock()
		a.unifiedCfg = ucfg
		a.unifiedDiag = udiag
		a.unifiedDiagMu.Unlock()

		writeJSON(w, map[string]any{
			"ok":       true,
			"location": a.configStore.Location(),
		})
		return

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *Analyzer) applyRuntimeOverrideBestEffort(overrideYaml string) {
	if strings.TrimSpace(overrideYaml) == "" {
		return
	}
	var o struct {
		Analyzer struct {
			CollectorURL       string   `yaml:"collectorUrl"`
			PrometheusURL      string   `yaml:"prometheusUrl"`
			CORSAllowedOrigins []string `yaml:"corsAllowedOrigins"`
		} `yaml:"analyzer"`
		LLM struct {
			Provider    string  `yaml:"provider"`
			Endpoint    string  `yaml:"endpoint"`
			Model       string  `yaml:"model"`
			MaxTokens   int     `yaml:"maxTokens"`
			Temperature float64 `yaml:"temperature"`
		} `yaml:"llm"`
		Server struct {
			BindAddress string `yaml:"bindAddress"`
			APIPort     int    `yaml:"apiPort"`
			MetricsPort int    `yaml:"metricsPort"`
		} `yaml:"server"`
	}
	if err := yaml.Unmarshal([]byte(overrideYaml), &o); err != nil {
		return
	}

	if strings.TrimSpace(o.Analyzer.CollectorURL) != "" {
		a.setCollectorURL(o.Analyzer.CollectorURL)
	}
	// Note: Prometheus/CORS are read in other parts of the analyzer; those will
	// take effect on the next refresh/restart. We still keep them persisted.

	// Update in-memory LLM config used by report status + LLM calls.
	// (We do not accept API keys via runtime override.)
	a.configMu.Lock()
	if strings.TrimSpace(o.LLM.Provider) != "" {
		a.config.LLMBackend = strings.TrimSpace(o.LLM.Provider)
	}
	if strings.TrimSpace(o.LLM.Endpoint) != "" {
		a.config.LLMEndpoint = strings.TrimSpace(o.LLM.Endpoint)
	}
	if strings.TrimSpace(o.LLM.Model) != "" {
		a.config.LLMModel = strings.TrimSpace(o.LLM.Model)
	}
	if o.LLM.MaxTokens > 0 {
		a.config.MaxTokens = o.LLM.MaxTokens
	}
	if o.LLM.Temperature > 0 {
		a.config.Temperature = o.LLM.Temperature
	}
	a.configMu.Unlock()
}

// handleHistory returns history of reports
func (a *Analyzer) handleHistory(w http.ResponseWriter, r *http.Request) {
	a.reportMu.RLock()
	history := a.reportHistory
	a.reportMu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(history)
}

// handleDNSHealth proxies the DNS metrics from the collector
func (a *Analyzer) handleDNSHealth(w http.ResponseWriter, r *http.Request) {
	req, err := http.NewRequestWithContext(r.Context(), "GET", a.getCollectorURL()+"/api/v1/dns/health", nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	resp, err := a.httpClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		http.Error(w, "DNS health unavailable", http.StatusServiceUnavailable)
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", "application/json")
	io.Copy(w, resp.Body)
}

// handlePodLogs proxies pod logs from the collector
func (a *Analyzer) handlePodLogs(w http.ResponseWriter, r *http.Request) {
	targetURL := a.getCollectorURL() + r.URL.Path
	if r.URL.RawQuery != "" {
		targetURL += "?" + r.URL.RawQuery
	}

	req, err := http.NewRequestWithContext(r.Context(), "GET", targetURL, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	resp, err := a.httpClient.Do(req)
	if err != nil {
		http.Error(w, "Failed to fetch pod logs", http.StatusServiceUnavailable)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		http.Error(w, "Error fetching pod logs", resp.StatusCode)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	io.Copy(w, resp.Body)
}

// Stop gracefully stops the analyzer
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
