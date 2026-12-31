package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	maxMultiClusterBytes  = 1 << 20 // 1 MiB body limit
	maxRegisteredClusters = 500
	clusterStaleAfter     = 3 * time.Minute
)

var validClusterIdentRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$`)

func isValidClusterIdent(s string) bool {
	return validClusterIdentRe.MatchString(s)
}

// ClusterTelemetrySummary holds the latest aggregated health snapshot pushed
// by a spoke cluster agent.
type ClusterTelemetrySummary struct {
	TotalNodes    int `json:"totalNodes"`
	TotalPods     int `json:"totalPods"`
	HealthyPods   int `json:"healthyPods"`
	OpenIncidents int `json:"openIncidents"`
	HealthScore   int `json:"healthScore"`
}

// ClusterRegistration describes a managed spoke cluster in the federated
// control plane.
type ClusterRegistration struct {
	ID            string                  `json:"id"`
	Tenant        string                  `json:"tenant"`
	Region        string                  `json:"region,omitempty"`
	Environment   string                  `json:"environment,omitempty"`
	Status        string                  `json:"status"` // online | stale | pending
	LastHeartbeat time.Time               `json:"lastHeartbeat,omitempty"`
	RegisteredAt  time.Time               `json:"registeredAt"`
	Summary       ClusterTelemetrySummary `json:"summary"`
}

// MultiClusterRegistry manages push-agent spoke clusters with tenant
// isolation (SRE-10).
type MultiClusterRegistry struct {
	mu       sync.RWMutex
	maxCount int
	clusters map[string]*ClusterRegistration
}

func NewMultiClusterRegistry(maxCount int) *MultiClusterRegistry {
	if maxCount <= 0 {
		maxCount = maxRegisteredClusters
	}
	return &MultiClusterRegistry{
		maxCount: maxCount,
		clusters: make(map[string]*ClusterRegistration),
	}
}

func isAdminPrincipal(user string) bool {
	admins := strings.TrimSpace(os.Getenv("AUTH_ADMIN_USERS"))
	if admins == "" {
		return false
	}
	for _, raw := range strings.Split(admins, ",") {
		if a := strings.TrimSpace(raw); a != "" && strings.EqualFold(a, user) {
			return true
		}
	}
	return false
}

// tenantFromRequest resolves the caller's tenant scope.
//   - Admins listed in AUTH_ADMIN_USERS may access all tenants (returns "").
//   - If AUTH_TENANT_MAP maps the principal to a tenant, that server-side
//     mapping always wins (prevents X-Tenant-ID spoofing).
//   - Otherwise falls back to X-Tenant-ID when provided, or "" (unrestricted
//     single-tenant default).
func tenantFromRequest(r *http.Request) string {
	user := authUserFromContext(r.Context())
	if isAdminPrincipal(user) {
		return ""
	}
	tenantMap := strings.TrimSpace(os.Getenv("AUTH_TENANT_MAP"))
	if tenantMap != "" {
		// Format: "user1=tenantA,user2=tenantB"
		for _, pair := range strings.Split(tenantMap, ",") {
			kv := strings.SplitN(strings.TrimSpace(pair), "=", 2)
			if len(kv) == 2 && strings.EqualFold(strings.TrimSpace(kv[0]), user) {
				return strings.TrimSpace(kv[1])
			}
		}
	}
	return strings.TrimSpace(r.Header.Get("X-Tenant-ID"))
}

func (m *MultiClusterRegistry) computeStatus(c *ClusterRegistration, now time.Time) string {
	if c.LastHeartbeat.IsZero() {
		return "pending"
	}
	if now.Sub(c.LastHeartbeat) > clusterStaleAfter {
		return "stale"
	}
	return "online"
}

func (m *MultiClusterRegistry) Register(reg ClusterRegistration) (*ClusterRegistration, error) {
	if !isValidClusterIdent(reg.ID) {
		return nil, fmt.Errorf("invalid cluster id %q", reg.ID)
	}
	if reg.Tenant == "" {
		reg.Tenant = "default"
	}
	if !isValidClusterIdent(reg.Tenant) {
		return nil, fmt.Errorf("invalid tenant %q", reg.Tenant)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	existing, exists := m.clusters[reg.ID]
	if !exists && len(m.clusters) >= m.maxCount {
		return nil, fmt.Errorf("cluster registry limit reached (%d)", m.maxCount)
	}
	now := time.Now().UTC()
	if exists {
		existing.Region = reg.Region
		existing.Environment = reg.Environment
		existing.Status = m.computeStatus(existing, now)
		cp := *existing
		return &cp, nil
	}
	rec := &ClusterRegistration{
		ID:           reg.ID,
		Tenant:       reg.Tenant,
		Region:       reg.Region,
		Environment:  reg.Environment,
		Status:       "pending",
		RegisteredAt: now,
	}
	m.clusters[reg.ID] = rec
	cp := *rec
	return &cp, nil
}

func (m *MultiClusterRegistry) Heartbeat(id, tenantScope string, sum ClusterTelemetrySummary) (*ClusterRegistration, int, error) {
	if !isValidClusterIdent(id) {
		return nil, http.StatusBadRequest, fmt.Errorf("invalid cluster id %q", id)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.clusters[id]
	if !ok {
		return nil, http.StatusNotFound, fmt.Errorf("cluster %q not found", id)
	}
	if tenantScope != "" && c.Tenant != tenantScope {
		return nil, http.StatusForbidden, fmt.Errorf("forbidden: cluster belongs to another tenant")
	}
	if sum.HealthScore < 0 {
		sum.HealthScore = 0
	} else if sum.HealthScore > 100 {
		sum.HealthScore = 100
	}
	c.Summary = sum
	c.LastHeartbeat = time.Now().UTC()
	c.Status = "online"
	cp := *c
	return &cp, http.StatusOK, nil
}

func (m *MultiClusterRegistry) Get(id, tenantScope string) (*ClusterRegistration, int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	c, ok := m.clusters[id]
	if !ok {
		return nil, http.StatusNotFound, fmt.Errorf("cluster %q not found", id)
	}
	if tenantScope != "" && c.Tenant != tenantScope {
		return nil, http.StatusForbidden, fmt.Errorf("forbidden: cluster belongs to another tenant")
	}
	cp := *c
	cp.Status = m.computeStatus(&cp, time.Now().UTC())
	return &cp, http.StatusOK, nil
}

func (m *MultiClusterRegistry) Delete(id, tenantScope string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.clusters[id]
	if !ok {
		return http.StatusNotFound, fmt.Errorf("cluster %q not found", id)
	}
	if tenantScope != "" && c.Tenant != tenantScope {
		return http.StatusForbidden, fmt.Errorf("forbidden: cluster belongs to another tenant")
	}
	delete(m.clusters, id)
	return http.StatusOK, nil
}

func (m *MultiClusterRegistry) List(tenantScope string) []ClusterRegistration {
	m.mu.RLock()
	defer m.mu.RUnlock()
	now := time.Now().UTC()
	out := make([]ClusterRegistration, 0, len(m.clusters))
	for _, c := range m.clusters {
		if tenantScope != "" && c.Tenant != tenantScope {
			continue
		}
		cp := *c
		cp.Status = m.computeStatus(&cp, now)
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (m *MultiClusterRegistry) Summary(tenantScope string) map[string]any {
	clusters := m.List(tenantScope)
	var online, stale, pending, nodes, pods, healthy, incidents, scoreSum, scored int
	for _, c := range clusters {
		switch c.Status {
		case "online":
			online++
		case "stale":
			stale++
		default:
			pending++
		}
		nodes += c.Summary.TotalNodes
		pods += c.Summary.TotalPods
		healthy += c.Summary.HealthyPods
		incidents += c.Summary.OpenIncidents
		if !c.LastHeartbeat.IsZero() {
			scoreSum += c.Summary.HealthScore
			scored++
		}
	}
	avgScore := 0
	if scored > 0 {
		avgScore = scoreSum / scored
	}
	return map[string]any{
		"totalClusters": len(clusters),
		"online":        online,
		"stale":         stale,
		"pending":       pending,
		"totalNodes":    nodes,
		"totalPods":     pods,
		"healthyPods":   healthy,
		"openIncidents": incidents,
		"avgHealth":     avgScore,
	}
}

func (m *MultiClusterRegistry) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/clusters/summary", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, m.Summary(tenantFromRequest(r)))
	})

	mux.HandleFunc("GET /api/v1/clusters", func(w http.ResponseWriter, r *http.Request) {
		list := m.List(tenantFromRequest(r))
		writeJSON(w, map[string]any{"clusters": list, "totalCount": len(list)})
	})

	mux.HandleFunc("POST /api/v1/clusters", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxMultiClusterBytes)
		var req ClusterRegistration
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if scope := tenantFromRequest(r); scope != "" {
			if req.Tenant != "" && req.Tenant != scope {
				writeJSONError(w, http.StatusForbidden, "tenant_mismatch", "cannot register cluster for another tenant")
				return
			}
			req.Tenant = scope
		}
		rec, err := m.Register(req)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "registration_failed", err.Error())
			return
		}
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, rec)
	})

	mux.HandleFunc("GET /api/v1/clusters/{id}", func(w http.ResponseWriter, r *http.Request) {
		rec, status, err := m.Get(r.PathValue("id"), tenantFromRequest(r))
		if err != nil {
			writeJSONError(w, status, "cluster_error", err.Error())
			return
		}
		writeJSON(w, rec)
	})

	mux.HandleFunc("POST /api/v1/clusters/{id}/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxMultiClusterBytes)
		var sum ClusterTelemetrySummary
		if err := json.NewDecoder(r.Body).Decode(&sum); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		rec, status, err := m.Heartbeat(r.PathValue("id"), tenantFromRequest(r), sum)
		if err != nil {
			writeJSONError(w, status, "heartbeat_failed", err.Error())
			return
		}
		writeJSON(w, rec)
	})

	mux.HandleFunc("DELETE /api/v1/clusters/{id}", func(w http.ResponseWriter, r *http.Request) {
		status, err := m.Delete(r.PathValue("id"), tenantFromRequest(r))
		if err != nil {
			writeJSONError(w, status, "delete_failed", err.Error())
			return
		}
		writeJSON(w, map[string]any{"status": "deleted", "id": r.PathValue("id")})
	})
}
