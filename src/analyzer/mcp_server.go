package main

import (
	"context"
	"encoding/json"
	"net/http"
)

type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type mcpCallParams struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments,omitempty"`
}

func mcpToolInputSchema(name string) map[string]any {
	strProp := func(desc string) map[string]any {
		return map[string]any{"type": "string", "description": desc}
	}
	intProp := func(desc string) map[string]any {
		return map[string]any{"type": "integer", "description": desc}
	}
	boolProp := func(desc string) map[string]any {
		return map[string]any{"type": "boolean", "description": desc}
	}
	props := map[string]any{}
	switch name {
	case "list_incidents", "list_recommendations", "list_security_findings":
		props["limit"] = intProp("Maximum number of items to return")
	case "list_error_groups":
		props["limit"] = intProp("Maximum number of groups to return")
		props["namespace"] = strProp("Optional Kubernetes namespace filter")
	case "get_pods", "get_ingresses", "get_service_accounts", "get_secret_metadata", "get_rbac_bindings":
		props["namespace"] = strProp("Optional Kubernetes namespace filter")
	case "get_events":
		props["namespace"] = strProp("Kubernetes namespace")
		props["involvedObject"] = strProp("Optional object name filter")
	case "describe_pod":
		props["namespace"] = strProp("Kubernetes namespace")
		props["pod"] = strProp("Pod name")
	case "pod_logs":
		props["namespace"] = strProp("Kubernetes namespace")
		props["pod"] = strProp("Pod name")
		props["container"] = strProp("Optional container name")
		props["previous"] = boolProp("Read logs from previous terminated container")
	case "rollout_status":
		props["namespace"] = strProp("Kubernetes namespace")
		props["deployment"] = strProp("Deployment name")
	case "job_status":
		props["namespace"] = strProp("Kubernetes namespace")
		props["job"] = strProp("Job name")
	case "secret_keys":
		props["namespace"] = strProp("Kubernetes namespace")
		props["name"] = strProp("Secret name (metadata only, never values)")
	case "get_service_endpoints":
		props["namespace"] = strProp("Kubernetes namespace")
		props["service"] = strProp("Service name")
	case "lb_summary":
		props["lbName"] = strProp("Load balancer name")
	case "query_prometheus":
		props["query"] = strProp("PromQL instant query expression")
	}
	return map[string]any{
		"type":       "object",
		"properties": props,
	}
}

// RegisterMCPRoutes exposes Hetu's read-only AgentHarness tools via a thin
// JSON-RPC 2.0 MCP endpoint (POST /api/v1/mcp) so external agent runtimes such
// as hellodk/champ (cli-rs) can drive Hetu without duplicating the agent loop.
func (h *AgentHarness) RegisterMCPRoutes(mux *http.ServeMux, auditFn func(tool, tier string, args map[string]any)) {
	mux.HandleFunc("POST /api/v1/mcp", func(w http.ResponseWriter, r *http.Request) {
		var req mcpRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{
				"jsonrpc": "2.0",
				"id":      nil,
				"error":   map[string]any{"code": -32700, "message": "parse error"},
			})
			return
		}

		switch req.Method {
		case "initialize":
			writeJSON(w, map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": "2024-11-05",
					"serverInfo":      map[string]any{"name": "hetu-mcp", "version": "1.0.0"},
					"capabilities":    map[string]any{"tools": map[string]any{}},
				},
			})

		case "tools/list":
			catalog := h.Catalog()
			tools := make([]map[string]any, 0, len(catalog))
			for _, spec := range catalog {
				if spec.Tier == agentTierMutatingBlocked {
					continue
				}
				tools = append(tools, map[string]any{
					"name":        spec.Name,
					"description": spec.Description,
					"inputSchema": mcpToolInputSchema(spec.Name),
				})
			}
			writeJSON(w, map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"tools": tools},
			})

		case "tools/call":
			var params mcpCallParams
			if err := json.Unmarshal(req.Params, &params); err != nil || params.Name == "" {
				writeJSON(w, map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error":   map[string]any{"code": -32602, "message": "invalid params"},
				})
				return
			}
			h.mu.RLock()
			tool, ok := h.tools[params.Name]
			h.mu.RUnlock()
			if !ok || tool.spec.Tier == agentTierMutatingBlocked {
				writeJSON(w, map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error":   map[string]any{"code": -32601, "message": "tool not found or blocked"},
				})
				return
			}
			if auditFn != nil {
				auditFn(params.Name, tool.spec.Tier, params.Arguments)
			}
			ctx, cancel := context.WithTimeout(r.Context(), h.wallClockBudget)
			defer cancel()
			ref, snippet, err := tool.fn(ctx, params.Arguments)
			if err != nil {
				writeJSON(w, map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"isError": true,
						"content": []map[string]any{{"type": "text", "text": err.Error()}},
					},
				})
				return
			}
			writeJSON(w, map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"isError": false,
					"content": []map[string]any{{"type": "text", "text": snippet}},
					"meta":    map[string]any{"ref": ref, "tier": tool.spec.Tier},
				},
			})

		default:
			writeJSON(w, map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   map[string]any{"code": -32601, "message": "method not found"},
			})
		}
	})
}
