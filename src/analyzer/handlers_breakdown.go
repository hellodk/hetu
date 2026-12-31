package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	types "github.com/hellodk/hetu/pkg/types"
)

// severityForRule maps a scoring rule name and its point impact to the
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
// for a single scoring rule at Level 3 of the drill-down.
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

// handleResourceImpact returns every scoring rule that a single resource
// contributes to, with static remediation hints.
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
	_ = kind
	for _, r := range ded.AllResources {
		if r == nsName || r == name {
			return true
		}
	}
	return false
}

func parseResourceIdentifier(s, rule string) types.BreakdownResource {
	kind := inferKindForRule(rule)
	ns, name := "", s
	if idx := strings.Index(s, "/"); idx > 0 {
		ns = s[:idx]
		name = s[idx+1:]
	}
	return types.BreakdownResource{Kind: kind, Namespace: ns, Name: name}
}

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
