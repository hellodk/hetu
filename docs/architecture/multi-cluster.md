# Multi-Cluster Federated Control Plane (Push-Agent Model)

Hetu uses a **push-agent** topology for multi-cluster aggregation so the central control plane never stores spoke cluster-admin kubeconfigs.

## Topology

1. **Spoke clusters** run a lightweight collector/analyzer pushing periodic summary heartbeats outbound over HTTPS.
2. **Central control plane** (`hetu-analyzer`) exposes tenant-scoped fleet APIs:
   - `POST /api/v1/clusters` — register or update a spoke cluster (`id`, `tenant`, `region`, `environment`)
   - `POST /api/v1/clusters/{id}/heartbeat` — push latest node/pod/incident/health-score summary
   - `GET /api/v1/clusters` — list clusters scoped to the caller's tenant
   - `GET /api/v1/clusters/{id}` — retrieve a cluster's live status (`online` / `stale` / `pending`)
   - `DELETE /api/v1/clusters/{id}` — deregister a spoke cluster
   - `GET /api/v1/clusters/summary` — aggregate fleet health across the caller's tenant

## Tenant Isolation

- Principals listed in `AUTH_ADMIN_USERS` have cross-tenant visibility.
- Non-admin principals are scoped by `X-Tenant-ID` or `AUTH_TENANT_MAP` (`user1=tenantA,user2=tenantB`).
- Cross-tenant reads, heartbeats, and deletes return `403 Forbidden`.
- All cluster and tenant IDs are validated against `^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$`.
