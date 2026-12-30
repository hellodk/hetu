package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	agentDefaultMaxHops      = 4
	agentDefaultMaxPerHop    = 3
	agentDefaultWallBudget   = 5 * time.Minute
	agentMaxSnippetBytes     = 2000
	agentTierReadOnly        = "read_only"
	agentTierExternalRead    = "external_read"
	agentTierMutatingBlocked = "mutating"
)

// ToolCallRequest is one structured tool invocation returned by a planner.
type ToolCallRequest struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args,omitempty"`
}

// EvidenceEntry is a single grounded record appended to the EvidenceBlackboard.
type EvidenceEntry struct {
	ID        string    `json:"id"`
	Source    string    `json:"source"`
	Ref       string    `json:"ref"`
	Snippet   string    `json:"snippet"`
	Timestamp time.Time `json:"timestamp"`
}

// ToolSpec describes a registered tool and its security tier.
type ToolSpec struct {
	Name        string `json:"name"`
	Category    string `json:"category"`
	Tier        string `json:"tier"`
	Description string `json:"description"`
}

// HarnessToolFunc executes a registered tool and returns (ref, snippet, error).
type HarnessToolFunc func(ctx context.Context, args map[string]any) (string, string, error)

type registeredHarnessTool struct {
	spec ToolSpec
	fn   HarnessToolFunc
}

// AgentHarness provides a bounded, read-only, cycle-guarded tool-calling loop
// and shared EvidenceBlackboard inspired by champ's agent harness.
type AgentHarness struct {
	mu              sync.RWMutex
	tools           map[string]registeredHarnessTool
	maxHops         int
	maxToolsPerHop  int
	wallClockBudget time.Duration
}

// NewAgentHarness creates a harness with strict SRE safety defaults.
func NewAgentHarness() *AgentHarness {
	return &AgentHarness{
		tools:           make(map[string]registeredHarnessTool),
		maxHops:         agentDefaultMaxHops,
		maxToolsPerHop:  agentDefaultMaxPerHop,
		wallClockBudget: agentDefaultWallBudget,
	}
}

// Register adds a tool to the harness catalog.
func (h *AgentHarness) Register(spec ToolSpec, fn HarnessToolFunc) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.tools[spec.Name] = registeredHarnessTool{spec: spec, fn: fn}
}

// Catalog returns a sorted snapshot of registered tools (safe for API exposure).
func (h *AgentHarness) Catalog() []ToolSpec {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]ToolSpec, 0, len(h.tools))
	for _, t := range h.tools {
		out = append(out, t.spec)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Category != out[j].Category {
			return out[i].Category < out[j].Category
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// RegisterRoutes exposes the read-only tool catalog for UI/operator inspection.
func (h *AgentHarness) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/agent/tools", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{
			"tools":           h.Catalog(),
			"maxHops":         h.maxHops,
			"maxToolsPerHop":  h.maxToolsPerHop,
			"wallClockBudget": h.wallClockBudget.String(),
		})
	})
}

// EvidenceBlackboard stores grounded evidence collected across agent hops.
type EvidenceBlackboard struct {
	mu      sync.Mutex
	entries []EvidenceEntry
}

// Add appends a new evidence record and returns its assigned ID (e.g. "EV-1").
func (b *EvidenceBlackboard) Add(source, ref, snippet string) EvidenceEntry {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(snippet) > agentMaxSnippetBytes {
		snippet = snippet[:agentMaxSnippetBytes] + "...(truncated)"
	}
	entry := EvidenceEntry{
		ID:        fmt.Sprintf("EV-%d", len(b.entries)+1),
		Source:    source,
		Ref:       ref,
		Snippet:   snippet,
		Timestamp: time.Now().UTC(),
	}
	b.entries = append(b.entries, entry)
	return entry
}

// Entries returns a copy of all collected evidence entries.
func (b *EvidenceBlackboard) Entries() []EvidenceEntry {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]EvidenceEntry, len(b.entries))
	copy(out, b.entries)
	return out
}

// FormatForPrompt renders the blackboard into a grounded prompt block.
func (b *EvidenceBlackboard) FormatForPrompt() string {
	entries := b.Entries()
	if len(entries) == 0 {
		return "(no tool evidence collected)"
	}
	var sb strings.Builder
	for _, e := range entries {
		fmt.Fprintf(&sb, "[%s] source=%s ref=%s\n%s\n\n", e.ID, e.Source, e.Ref, e.Snippet)
	}
	return strings.TrimSpace(sb.String())
}

// LoopResult summarizes a bounded plan -> act -> observe run.
type LoopResult struct {
	HopsExecuted int
	CallsRun     int
	SkippedCalls int
	Evidence     []EvidenceEntry
	StopReason   string
}

// PlannerFunc returns the next batch of tool calls given the current blackboard.
// Returning an empty slice signals that enough evidence has been gathered.
type PlannerFunc func(ctx context.Context, hop int, board *EvidenceBlackboard) ([]ToolCallRequest, error)

func canonicalCallKey(req ToolCallRequest) string {
	argsBytes, _ := json.Marshal(req.Args)
	return req.Name + ":" + string(argsBytes)
}

// RunLoop runs a bounded plan -> act -> observe loop with strict read-only
// allowlist enforcement, cycle deduplication, hop caps, and wall-clock budget.
func (h *AgentHarness) RunLoop(ctx context.Context, planner PlannerFunc) LoopResult {
	budgetCtx, cancel := context.WithTimeout(ctx, h.wallClockBudget)
	defer cancel()

	board := &EvidenceBlackboard{}
	seen := make(map[string]bool)
	res := LoopResult{StopReason: "max_hops"}

	for hop := 1; hop <= h.maxHops; hop++ {
		if budgetCtx.Err() != nil {
			res.StopReason = "timeout"
			break
		}
		calls, err := planner(budgetCtx, hop, board)
		if err != nil {
			log.Warn().Err(err).Int("hop", hop).Msg("agent harness planner error")
			res.StopReason = "planner_error"
			break
		}
		if len(calls) == 0 {
			res.StopReason = "planner_done"
			break
		}
		res.HopsExecuted++
		if len(calls) > h.maxToolsPerHop {
			res.SkippedCalls += len(calls) - h.maxToolsPerHop
			calls = calls[:h.maxToolsPerHop]
		}

		progress := false
		for _, req := range calls {
			key := canonicalCallKey(req)
			if seen[key] {
				res.SkippedCalls++
				continue
			}
			seen[key] = true

			h.mu.RLock()
			tool, ok := h.tools[req.Name]
			h.mu.RUnlock()
			if !ok {
				log.Warn().Str("tool", req.Name).Msg("agent harness rejected unknown tool")
				res.SkippedCalls++
				continue
			}
			if tool.spec.Tier == agentTierMutatingBlocked {
				log.Warn().Str("tool", req.Name).Msg("agent harness blocked mutating tool in RCA mode")
				res.SkippedCalls++
				continue
			}

			ref, snippet, err := tool.fn(budgetCtx, req.Args)
			res.CallsRun++
			progress = true
			if err != nil {
				board.Add(req.Name, req.Name, "error: "+err.Error())
				continue
			}
			board.Add(req.Name, ref, snippet)
		}

		if !progress {
			res.StopReason = "cycle_guard"
			break
		}
	}

	res.Evidence = board.Entries()
	return res
}

// ---------------------------------------------------------------------------
// Outbound Web Search Query Scrubber (for opt-in external search)
// ---------------------------------------------------------------------------

var (
	reIPv4    = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	reAWSARN  = regexp.MustCompile(`arn:aws:[a-z0-9-]+:[a-z0-9-]*:\d{0,12}:[^\s"']+`)
	reAcctID  = regexp.MustCompile(`\b\d{12}\b`)
	reEmail   = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	reBearer  = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._\-]+`)
	rePodHash = regexp.MustCompile(`-[a-f0-9]{8,10}-[a-z0-9]{5}\b`)
)

// ScrubSearchQuery removes sensitive cluster/cloud identifiers before an
// outbound web search query leaves the environment.
func ScrubSearchQuery(q string) string {
	q = reAWSARN.ReplaceAllString(q, "[arn]")
	q = reBearer.ReplaceAllString(q, "Bearer [redacted]")
	q = reEmail.ReplaceAllString(q, "[email]")
	q = reIPv4.ReplaceAllString(q, "[ip]")
	q = reAcctID.ReplaceAllString(q, "[account]")
	q = rePodHash.ReplaceAllString(q, "")
	return strings.TrimSpace(q)
}

// ---------------------------------------------------------------------------
// Default Tool Registration (existing ChatEngine + LB/Ingress + Network/Pod)
// ---------------------------------------------------------------------------

// BuildDefaultAgentHarness wires all existing read-only chat tools plus
// LB/Ingress, Service Endpoints, Events, and Node Condition tools.
func BuildDefaultAgentHarness(a *Analyzer, cs kubernetes.Interface) *AgentHarness {
	h := NewAgentHarness()

	// Wrap existing 12 read-only chat tools if chatEngine is available.
	if a != nil && a.chatEngine != nil {
		for _, spec := range chatToolSpecs() {
			name := spec.Name
			h.Register(ToolSpec{
				Name:        name,
				Category:    "cluster",
				Tier:        agentTierReadOnly,
				Description: spec.Description,
			}, func(ctx context.Context, args map[string]any) (string, string, error) {
				tr := a.chatEngine.runTool(ctx, name, args)
				ref := name
				if len(tr.Citations) > 0 && tr.Citations[0].Ref != "" {
					ref = tr.Citations[0].Ref
				}
				return ref, tr.Text, nil
			})
		}
	}

	// ALB / NLB / Ingress tools wrapping existing LBLogAggregator & IngressScanner.
	if a != nil && a.lbLogAggregator != nil {
		h.Register(ToolSpec{
			Name:        "lb_list",
			Category:    "edge_lb",
			Tier:        agentTierReadOnly,
			Description: "List observed and configured ALB/NLB load balancers",
		}, func(_ context.Context, _ map[string]any) (string, string, error) {
			a.lbLogAggregator.mu.RLock()
			defer a.lbLogAggregator.mu.RUnlock()
			raw, _ := json.Marshal(map[string]any{
				"observed":   a.lbLogAggregator.configs,
				"configured": a.lbLogAggregator.desiredConfigs,
			})
			return "lb_list", string(raw), nil
		})

		h.Register(ToolSpec{
			Name:        "lb_summary",
			Category:    "edge_lb",
			Tier:        agentTierReadOnly,
			Description: "Return 2xx/4xx/5xx counts and recent error samples for a load balancer",
		}, func(_ context.Context, args map[string]any) (string, string, error) {
			lbName := argStr(args, "lbName")
			a.lbLogAggregator.mu.RLock()
			defer a.lbLogAggregator.mu.RUnlock()
			reqs := a.lbLogAggregator.requests[lbName]
			var c2, c4, c5 int
			for _, r := range reqs {
				switch statusClass(r.ELBStatus) {
				case "2xx":
					c2++
				case "4xx":
					c4++
				case "5xx":
					c5++
				}
			}
			raw, _ := json.Marshal(map[string]any{
				"lbName":        lbName,
				"totalRequests": len(reqs),
				"count2xx":      c2,
				"count4xx":      c4,
				"count5xx":      c5,
			})
			return "lb:" + lbName, string(raw), nil
		})
	}

	if a != nil && a.ingressScanner != nil {
		h.Register(ToolSpec{
			Name:        "get_ingresses",
			Category:    "edge_lb",
			Tier:        agentTierReadOnly,
			Description: "List Kubernetes Ingress routes, hosts, TLS status, and backend services",
		}, func(_ context.Context, args map[string]any) (string, string, error) {
			ns := argStr(args, "namespace")
			a.ingressScanner.mu.RLock()
			defer a.ingressScanner.mu.RUnlock()
			filtered := make([]IngressInfo, 0, len(a.ingressScanner.ingresses))
			for _, ing := range a.ingressScanner.ingresses {
				if ns == "" || ing.Namespace == ns {
					filtered = append(filtered, ing)
				}
			}
			raw, _ := json.Marshal(filtered)
			return "ingresses:" + ns, string(raw), nil
		})
	}

	// Targeted K8s read-only troubleshooting tools (Pod, Events, Network).
	if cs != nil {
		h.Register(ToolSpec{
			Name:        "get_events",
			Category:    "pod_troubleshooting",
			Tier:        agentTierReadOnly,
			Description: "Fetch recent Kubernetes Warning/Normal events for a namespace or object",
		}, func(ctx context.Context, args map[string]any) (string, string, error) {
			ns := argStr(args, "namespace")
			obj := argStr(args, "involvedObject")
			opts := metav1.ListOptions{Limit: 50}
			if obj != "" {
				opts.FieldSelector = "involvedObject.name=" + obj
			}
			evts, err := cs.CoreV1().Events(ns).List(ctx, opts)
			if err != nil {
				return "events:" + ns, "", err
			}
			var sb strings.Builder
			for _, ev := range evts.Items {
				fmt.Fprintf(&sb, "[%s] %s %s/%s: %s\n", ev.Type, ev.Reason, ev.Namespace, ev.InvolvedObject.Name, ev.Message)
			}
			if sb.Len() == 0 {
				return "events:" + ns, "(no events found)", nil
			}
			return "events:" + ns, sb.String(), nil
		})

		h.Register(ToolSpec{
			Name:        "get_service_endpoints",
			Category:    "network",
			Tier:        agentTierReadOnly,
			Description: "Check Service Endpoints to verify ready vs not-ready backend pod IPs",
		}, func(ctx context.Context, args map[string]any) (string, string, error) {
			ns := argStr(args, "namespace")
			svc := argStr(args, "service")
			ep, err := cs.CoreV1().Endpoints(ns).Get(ctx, svc, metav1.GetOptions{})
			if err != nil {
				return fmt.Sprintf("endpoints:%s/%s", ns, svc), "", err
			}
			ready, notReady := 0, 0
			for _, sub := range ep.Subsets {
				ready += len(sub.Addresses)
				notReady += len(sub.NotReadyAddresses)
			}
			raw, _ := json.Marshal(map[string]any{
				"namespace": ns,
				"service":   svc,
				"readyIPs":  ready,
				"notReady":  notReady,
			})
			return fmt.Sprintf("endpoints:%s/%s", ns, svc), string(raw), nil
		})

		h.Register(ToolSpec{
			Name:        "get_node_conditions",
			Category:    "cluster",
			Tier:        agentTierReadOnly,
			Description: "Inspect node Ready, MemoryPressure, DiskPressure, PIDPressure, and taints",
		}, func(ctx context.Context, _ map[string]any) (string, string, error) {
			nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
			if err != nil {
				return "nodes", "", err
			}
			var sb strings.Builder
			for _, n := range nodes.Items {
				var conds []string
				for _, c := range n.Status.Conditions {
					if c.Status == "True" || c.Type == "Ready" {
						conds = append(conds, fmt.Sprintf("%s=%s", c.Type, c.Status))
					}
				}
				fmt.Fprintf(&sb, "%s: %s (taints=%d)\n", n.Name, strings.Join(conds, ", "), len(n.Spec.Taints))
			}
			return "nodes", sb.String(), nil
		})

		h.Register(ToolSpec{
			Name:        "get_service_accounts",
			Category:    "security_rbac",
			Tier:        agentTierReadOnly,
			Description: "List ServiceAccounts with IRSA role ARN annotations, automountServiceAccountToken, and imagePullSecret names (no token values)",
		}, func(ctx context.Context, args map[string]any) (string, string, error) {
			ns := argStr(args, "namespace")
			list, err := cs.CoreV1().ServiceAccounts(ns).List(ctx, metav1.ListOptions{Limit: 100})
			if err != nil {
				return "serviceaccounts:" + ns, "", err
			}
			type saSummary struct {
				Namespace string `json:"namespace"`
				Name      string `json:"name"`
				RoleARN   string `json:"roleArn,omitempty"`
				Automount *bool  `json:"automountToken,omitempty"`
				PullSecs  int    `json:"imagePullSecrets"`
			}
			out := make([]saSummary, 0, len(list.Items))
			for _, sa := range list.Items {
				out = append(out, saSummary{
					Namespace: sa.Namespace,
					Name:      sa.Name,
					RoleARN:   sa.Annotations["eks.amazonaws.com/role-arn"],
					Automount: sa.AutomountServiceAccountToken,
					PullSecs:  len(sa.ImagePullSecrets),
				})
			}
			raw, _ := json.Marshal(out)
			return "serviceaccounts:" + ns, string(raw), nil
		})

		h.Register(ToolSpec{
			Name:        "get_storage_classes",
			Category:    "storage",
			Tier:        agentTierReadOnly,
			Description: "List StorageClasses with provisioner, reclaimPolicy, volumeBindingMode, and allowVolumeExpansion",
		}, func(ctx context.Context, _ map[string]any) (string, string, error) {
			list, err := cs.StorageV1().StorageClasses().List(ctx, metav1.ListOptions{})
			if err != nil {
				return "storageclasses", "", err
			}
			type scSummary struct {
				Name        string `json:"name"`
				Provisioner string `json:"provisioner"`
				Reclaim     string `json:"reclaimPolicy,omitempty"`
				Binding     string `json:"volumeBindingMode,omitempty"`
				Expand      bool   `json:"allowVolumeExpansion"`
				Default     bool   `json:"isDefault"`
			}
			out := make([]scSummary, 0, len(list.Items))
			for _, sc := range list.Items {
				reclaim, binding, expand := "", "", false
				if sc.ReclaimPolicy != nil {
					reclaim = string(*sc.ReclaimPolicy)
				}
				if sc.VolumeBindingMode != nil {
					binding = string(*sc.VolumeBindingMode)
				}
				if sc.AllowVolumeExpansion != nil {
					expand = *sc.AllowVolumeExpansion
				}
				out = append(out, scSummary{
					Name:        sc.Name,
					Provisioner: sc.Provisioner,
					Reclaim:     reclaim,
					Binding:     binding,
					Expand:      expand,
					Default:     sc.Annotations["storageclass.kubernetes.io/is-default-class"] == "true",
				})
			}
			raw, _ := json.Marshal(out)
			return "storageclasses", string(raw), nil
		})

		h.Register(ToolSpec{
			Name:        "get_secret_metadata",
			Category:    "security_rbac",
			Tier:        agentTierReadOnly,
			Description: "List Secret names, types, and key names only (NEVER returns secret values or tokens)",
		}, func(ctx context.Context, args map[string]any) (string, string, error) {
			ns := argStr(args, "namespace")
			list, err := cs.CoreV1().Secrets(ns).List(ctx, metav1.ListOptions{Limit: 100})
			if err != nil {
				return "secrets:" + ns, "", err
			}
			type secMeta struct {
				Namespace string   `json:"namespace"`
				Name      string   `json:"name"`
				Type      string   `json:"type"`
				Keys      []string `json:"keys"`
			}
			out := make([]secMeta, 0, len(list.Items))
			for _, sec := range list.Items {
				keys := make([]string, 0, len(sec.Data))
				for k := range sec.Data {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				out = append(out, secMeta{
					Namespace: sec.Namespace,
					Name:      sec.Name,
					Type:      string(sec.Type),
					Keys:      keys,
				})
			}
			raw, _ := json.Marshal(out)
			return "secrets:" + ns, string(raw), nil
		})

		h.Register(ToolSpec{
			Name:        "get_rbac_bindings",
			Category:    "security_rbac",
			Tier:        agentTierReadOnly,
			Description: "List RoleBindings for a namespace mapping ServiceAccounts/subjects to Roles/ClusterRoles",
		}, func(ctx context.Context, args map[string]any) (string, string, error) {
			ns := argStr(args, "namespace")
			list, err := cs.RbacV1().RoleBindings(ns).List(ctx, metav1.ListOptions{Limit: 100})
			if err != nil {
				return "rolebindings:" + ns, "", err
			}
			type rbSummary struct {
				Namespace string   `json:"namespace"`
				Name      string   `json:"name"`
				RoleRef   string   `json:"roleRef"`
				Subjects  []string `json:"subjects"`
			}
			out := make([]rbSummary, 0, len(list.Items))
			for _, rb := range list.Items {
				subs := make([]string, 0, len(rb.Subjects))
				for _, s := range rb.Subjects {
					subs = append(subs, fmt.Sprintf("%s:%s/%s", s.Kind, s.Namespace, s.Name))
				}
				out = append(out, rbSummary{
					Namespace: rb.Namespace,
					Name:      rb.Name,
					RoleRef:   rb.RoleRef.Kind + "/" + rb.RoleRef.Name,
					Subjects:  subs,
				})
			}
			raw, _ := json.Marshal(out)
			return "rolebindings:" + ns, string(raw), nil
		})
	}

	return h
}
