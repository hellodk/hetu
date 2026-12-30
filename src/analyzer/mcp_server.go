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

// RegisterMCPRoutes exposes Hetu's read-only AgentHarness tools via a thin
// JSON-RPC 2.0 MCP endpoint (POST /api/v1/mcp) so external agent runtimes such
// as hellodk/champ (cli-rs) can drive Hetu without duplicating the agent loop.
func (h *AgentHarness) RegisterMCPRoutes(mux *http.ServeMux) {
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
					"inputSchema": map[string]any{
						"type":       "object",
						"properties": map[string]any{},
					},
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
