package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	types "github.com/hellodk/hetu/pkg/types"
)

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

func attachCollectorAuth(req *http.Request) {
	tok := strings.TrimSpace(os.Getenv("COLLECTOR_API_TOKEN"))
	if tok == "" {
		tok = strings.TrimSpace(os.Getenv("HETU_API_TOKEN"))
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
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
	attachCollectorAuth(req)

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
	attachCollectorAuth(req)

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
	attachCollectorAuth(req)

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
