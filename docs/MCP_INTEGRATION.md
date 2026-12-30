# Hetu MCP Integration (Champ `cli-rs` & OpenSRE)

Hetu exposes its **22 read-only SRE tools** as a thin JSON-RPC 2.0 MCP server at:

```text
POST http://<hetu-analyzer>:18081/api/v1/mcp
```

Supported methods: `initialize`, `tools/list` (with typed `inputSchema`), and `tools/call`. Every tool call is read-only (mutating tools are blocked by `AgentHarness`) and recorded in PostgreSQL `audit_log`.

## Authentication

When `HETU_API_TOKEN` is set on `hetu-analyzer`, pass:

```http
Authorization: Bearer <HETU_API_TOKEN>
```

## Champ (`hellodk/champ` `cli-rs/`)

Matches `McpServerConfig` in `cli-rs/src/mcp_client.rs` (see [.champ/mcp.json](file:///home/dk/Documents/git/k8s-cluster-health/.champ/mcp.json)):

```json
{
  "mcpServers": {
    "hetu": {
      "name": "hetu",
      "transport": "http",
      "url": "http://localhost:18081/api/v1/mcp",
      "args": [],
      "env": {},
      "headers": {},
      "allow_channel_events": false
    }
  }
}
```

## OpenSRE / Standard MCP Clients

Use [deploy/mcp/opensre-mcp.json](file:///home/dk/Documents/git/k8s-cluster-health/deploy/mcp/opensre-mcp.json):

```json
{
  "mcpServers": {
    "hetu": {
      "type": "http",
      "url": "http://localhost:18081/api/v1/mcp",
      "headers": {
        "Content-Type": "application/json"
      }
    }
  }
}
```

## Quick Smoke Test

```bash
curl -s -X POST http://localhost:18081/api/v1/mcp \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
```
