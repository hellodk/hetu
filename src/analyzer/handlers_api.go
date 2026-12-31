package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	ucconfig "github.com/hellodk/hetu/pkg/config"
	types "github.com/hellodk/hetu/pkg/types"
)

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
	attachCollectorAuth(req)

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
