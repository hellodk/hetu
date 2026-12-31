package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

func envFloat(key string, fallback float64) float64 {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v >= 0 {
			return v
		}
	}
	return fallback
}

// Default blended on-demand unit prices used ONLY when the user opts into
// viewing hypothetical cloud-equivalent estimates on local/on-prem clusters.
const (
	defaultCostPerCPUCoreMonth = 30.0
	defaultCostPerGiBMemMonth  = 4.0
)

type NamespaceCost struct {
	Namespace      string  `json:"namespace"`
	CPUCores       float64 `json:"cpuCores"`
	MemoryGiB      float64 `json:"memoryGiB"`
	MonthlyUSD     float64 `json:"monthlyUsd"`
	SharePercent   float64 `json:"sharePercent"`
	WorkloadSource string  `json:"source"`
}

type DailyCostPoint struct {
	Date       string  `json:"date"`
	DailyUSD   float64 `json:"dailyUsd"`
	CPUCores   float64 `json:"cpuCores"`
	MemoryGiB  float64 `json:"memoryGiB"`
}

type CostBreakdownResponse struct {
	PrometheusConfigured bool             `json:"prometheusConfigured"`
	AWSBillingConnected  bool             `json:"awsBillingConnected"`
	Currency             string           `json:"currency"`
	EstimationModel      string           `json:"estimationModel"`
	TotalMonthlyUSD      float64          `json:"totalMonthlyUsd"`
	TotalDailyUSD        float64          `json:"totalDailyUsd"`
	TopNamespaces        []NamespaceCost  `json:"topNamespaces"`
	DailyTrend           []DailyCostPoint `json:"dailyTrend"`
	Note                 string           `json:"note,omitempty"`
}

type promInstantResp struct {
	Status string `json:"status"`
	Data   struct {
		Result []struct {
			Metric map[string]string `json:"metric"`
			Value  []any             `json:"value"`
		} `json:"result"`
	} `json:"data"`
}

type promRangeResp struct {
	Status string `json:"status"`
	Data   struct {
		Result []struct {
			Values [][]any `json:"values"`
		} `json:"result"`
	} `json:"data"`
}

func promParseFloat(v any) float64 {
	s, ok := v.(string)
	if !ok {
		return 0
	}
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

func costQueryPromInstant(ctx context.Context, client *http.Client, baseURL, query string) (map[string]float64, error) {
	u := strings.TrimRight(baseURL, "/") + "/api/v1/query?query=" + url.QueryEscape(query)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("prometheus HTTP %d", resp.StatusCode)
	}
	var pr promInstantResp
	if err := json.NewDecoder(resp.Body).Decode(&pr); err != nil {
		return nil, err
	}
	out := make(map[string]float64, len(pr.Data.Result))
	for _, r := range pr.Data.Result {
		if len(r.Value) < 2 {
			continue
		}
		ns := r.Metric["namespace"]
		if ns == "" {
			continue
		}
		out[ns] = promParseFloat(r.Value[1])
	}
	return out, nil
}

func queryPromDailyTotals(ctx context.Context, client *http.Client, baseURL, query string) (map[string]float64, error) {
	end := time.Now().UTC()
	start := end.Add(-6 * 24 * time.Hour)
	q := url.Values{}
	q.Set("query", query)
	q.Set("start", strconv.FormatInt(start.Unix(), 10))
	q.Set("end", strconv.FormatInt(end.Unix(), 10))
	q.Set("step", "86400")
	u := strings.TrimRight(baseURL, "/") + "/api/v1/query_range?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("prometheus range HTTP %d", resp.StatusCode)
	}
	var pr promRangeResp
	if err := json.NewDecoder(resp.Body).Decode(&pr); err != nil {
		return nil, err
	}
	out := make(map[string]float64)
	if len(pr.Data.Result) == 0 {
		return out, nil
	}
	for _, pt := range pr.Data.Result[0].Values {
		if len(pt) < 2 {
			continue
		}
		ts, ok := pt[0].(float64)
		if !ok {
			continue
		}
		day := time.Unix(int64(ts), 0).UTC().Format("2006-01-02")
		out[day] = promParseFloat(pt[1])
	}
	return out, nil
}

func registerCostRoutes(mux *http.ServeMux) {
	client := &http.Client{Timeout: 8 * time.Second}

	mux.HandleFunc("GET /api/v1/cost/breakdown", func(w http.ResponseWriter, r *http.Request) {
		promURL := strings.TrimSpace(os.Getenv("PROMETHEUS_URL"))
		costPerCPUCoreMonth := envFloat("COST_PER_CPU_CORE_MONTH", defaultCostPerCPUCoreMonth)
		costPerGiBMemMonth := envFloat("COST_PER_GIB_MEM_MONTH", defaultCostPerGiBMemMonth)
		resp := CostBreakdownResponse{
			PrometheusConfigured: promURL != "",
			AWSBillingConnected:  false,
			Currency:             "USD",
			EstimationModel:      fmt.Sprintf("Live VictoriaMetrics/Prometheus resource usage (optional cloud-equivalent est.: $%.0f/core-mo + $%.0f/GiB-mo)", costPerCPUCoreMonth, costPerGiBMemMonth),
			TopNamespaces:        make([]NamespaceCost, 0),
			DailyTrend:           make([]DailyCostPoint, 0),
		}
		if promURL == "" {
			resp.Note = "PROMETHEUS_URL not configured. Set it in Settings → Telemetry to view per-namespace consumption and daily trends."
			writeJSON(w, resp)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()

		cpuMap, cpuErr := costQueryPromInstant(ctx, client, promURL, `sum by (namespace) (rate(container_cpu_usage_seconds_total{container!="",image!=""}[15m]))`)
		memMap, memErr := costQueryPromInstant(ctx, client, promURL, `sum by (namespace) (container_memory_working_set_bytes{container!="",image!=""}) / 1073741824`)
		if cpuErr != nil && memErr != nil {
			resp.Note = "Unable to query Prometheus/VictoriaMetrics: " + cpuErr.Error()
			writeJSON(w, resp)
			return
		}

		nsSet := make(map[string]bool)
		for ns := range cpuMap {
			nsSet[ns] = true
		}
		for ns := range memMap {
			nsSet[ns] = true
		}

		var totalMonthly float64
		items := make([]NamespaceCost, 0, len(nsSet))
		for ns := range nsSet {
			cpu := cpuMap[ns]
			mem := memMap[ns]
			monthly := cpu*costPerCPUCoreMonth + mem*costPerGiBMemMonth
			totalMonthly += monthly
			items = append(items, NamespaceCost{
				Namespace:      ns,
				CPUCores:       cpu,
				MemoryGiB:      mem,
				MonthlyUSD:     monthly,
				WorkloadSource: "prometheus",
			})
		}
		sort.Slice(items, func(i, j int) bool { return items[i].MonthlyUSD > items[j].MonthlyUSD })
		if totalMonthly > 0 {
			for i := range items {
				items[i].SharePercent = (items[i].MonthlyUSD / totalMonthly) * 100
			}
		}
		if len(items) > 12 {
			items = items[:12]
		}
		resp.TopNamespaces = items
		resp.TotalMonthlyUSD = totalMonthly
		resp.TotalDailyUSD = totalMonthly / 30.0

		// 7-day daily trend from VictoriaMetrics / Prometheus
		cpuDaily, _ := queryPromDailyTotals(ctx, client, promURL, `sum(rate(container_cpu_usage_seconds_total{container!="",image!=""}[1h]))`)
		memDaily, _ := queryPromDailyTotals(ctx, client, promURL, `sum(container_memory_working_set_bytes{container!="",image!=""}) / 1073741824`)
		daySet := make(map[string]bool)
		for d := range cpuDaily {
			daySet[d] = true
		}
		for d := range memDaily {
			daySet[d] = true
		}
		days := make([]string, 0, len(daySet))
		for d := range daySet {
			days = append(days, d)
		}
		sort.Strings(days)
		for _, d := range days {
			cpu := cpuDaily[d]
			mem := memDaily[d]
			dailyUSD := (cpu*costPerCPUCoreMonth + mem*costPerGiBMemMonth) / 30.0
			resp.DailyTrend = append(resp.DailyTrend, DailyCostPoint{
				Date:      d,
				DailyUSD:  dailyUSD,
				CPUCores:  cpu,
				MemoryGiB: mem,
			})
		}

		writeJSON(w, resp)
	})
}
