package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	types "github.com/hellodk/hetu/pkg/types"
)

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
