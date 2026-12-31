package main

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

var trivyVulnReportGVR = schema.GroupVersionResource{
	Group:    "aquasecurity.github.io",
	Version:  "v1alpha1",
	Resource: "vulnerabilityreports",
}

// TrivySummary aggregates CVE counts across all Trivy VulnerabilityReports.
type TrivySummary struct {
	Critical int `json:"critical"`
	High     int `json:"high"`
	Medium   int `json:"medium"`
	Low      int `json:"low"`
	Unknown  int `json:"unknown"`
	Reports  int `json:"reports"`
}

// TrivyReportItem is a concise summary of one VulnerabilityReport CRD.
type TrivyReportItem struct {
	Namespace string       `json:"namespace"`
	Name      string       `json:"name"`
	Image     string       `json:"image"`
	Scanner   string       `json:"scanner,omitempty"`
	Summary   TrivySummary `json:"summary"`
	UpdatedAt string       `json:"updatedAt,omitempty"`
}

// TrivyScanResponse is returned by GET /api/v1/security/vulnerabilities.
type TrivyScanResponse struct {
	Installed bool              `json:"installed"`
	ScannedAt string            `json:"scannedAt"`
	Summary   TrivySummary      `json:"summary"`
	Reports   []TrivyReportItem `json:"reports"`
	Message   string            `json:"message,omitempty"`
}

// scanTrivyVulnerabilities reads Trivy Operator VulnerabilityReport CRDs via
// the dynamic client. Returns Installed=false when the CRD is absent.
func scanTrivyVulnerabilities(ctx context.Context, dyn dynamic.Interface, namespace string) TrivyScanResponse {
	resp := TrivyScanResponse{
		ScannedAt: time.Now().UTC().Format(time.RFC3339),
		Reports:   []TrivyReportItem{},
	}
	if dyn == nil {
		resp.Message = "kubernetes dynamic client unavailable"
		return resp
	}

	listCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	var list *unstructured.UnstructuredList
	var err error
	if namespace != "" {
		list, err = dyn.Resource(trivyVulnReportGVR).Namespace(namespace).List(listCtx, metav1.ListOptions{Limit: 500})
	} else {
		list, err = dyn.Resource(trivyVulnReportGVR).List(listCtx, metav1.ListOptions{Limit: 500})
	}
	if err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			resp.Message = "Trivy Operator VulnerabilityReport CRD is not installed in this cluster"
			return resp
		}
		log.Warn().Err(err).Msg("trivy: failed to list VulnerabilityReports")
		resp.Message = err.Error()
		return resp
	}

	resp.Installed = true
	for _, item := range list.Items {
		r := parseTrivyReport(item)
		resp.Reports = append(resp.Reports, r)
		resp.Summary.Critical += r.Summary.Critical
		resp.Summary.High += r.Summary.High
		resp.Summary.Medium += r.Summary.Medium
		resp.Summary.Low += r.Summary.Low
		resp.Summary.Unknown += r.Summary.Unknown
		resp.Summary.Reports++
	}
	return resp
}

func parseTrivyReport(item unstructured.Unstructured) TrivyReportItem {
	out := TrivyReportItem{
		Namespace: item.GetNamespace(),
		Name:      item.GetName(),
	}
	report, _, _ := unstructured.NestedMap(item.Object, "report")
	if report == nil {
		return out
	}
	if repo, ok, _ := unstructured.NestedString(report, "artifact", "repository"); ok {
		tag, _, _ := unstructured.NestedString(report, "artifact", "tag")
		if tag != "" {
			out.Image = repo + ":" + tag
		} else {
			out.Image = repo
		}
	}
	if scanner, ok, _ := unstructured.NestedString(report, "scanner", "name"); ok {
		out.Scanner = scanner
	}
	if ts, ok, _ := unstructured.NestedString(report, "updateTimestamp"); ok {
		out.UpdatedAt = ts
	}
	if sumMap, ok, _ := unstructured.NestedMap(report, "summary"); ok {
		out.Summary = TrivySummary{
			Critical: intFromAny(sumMap["criticalCount"]),
			High:     intFromAny(sumMap["highCount"]),
			Medium:   intFromAny(sumMap["mediumCount"]),
			Low:      intFromAny(sumMap["lowCount"]),
			Unknown:  intFromAny(sumMap["unknownCount"]),
			Reports:  1,
		}
	}
	return out
}

func intFromAny(v any) int {
	switch n := v.(type) {
	case int64:
		return int(n)
	case int:
		return n
	case float64:
		return int(n)
	default:
		return 0
	}
}

func (a *Analyzer) handleTrivyVulnerabilities(w http.ResponseWriter, r *http.Request) {
	var dyn dynamic.Interface
	if a.workloadHandler != nil {
		dyn = a.workloadHandler.dynamic
	}
	ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
	writeJSON(w, scanTrivyVulnerabilities(r.Context(), dyn, ns))
}
