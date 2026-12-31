package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"sync"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/rs/zerolog/log"
)

const pgSnapshotInterval = 30 * time.Second

// PGPersister persists analyzer runtime state (incidents, error groups,
// RCA reports, and chat conversations) into PostgreSQL JSONB snapshots so
// state survives container restarts and Hetu updates.
type PGPersister struct {
	db     *sql.DB
	mu     sync.RWMutex
	lastAt time.Time
	lastOK bool
}

// OpenPGPersisterFromEnv connects to DATABASE_URL when set.
// When POSTGRES_REQUIRED=true, missing/unreachable Postgres fails fast.
// Otherwise returns nil (no-op) and logs a warning.
func OpenPGPersisterFromEnv(ctx context.Context) *PGPersister {
	required := os.Getenv("POSTGRES_REQUIRED") == "true"
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		if required {
			log.Fatal().Msg("POSTGRES_REQUIRED=true but DATABASE_URL is not set")
		}
		log.Info().Msg("DATABASE_URL not set; analyzer state will be in-memory only")
		return nil
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		if required {
			log.Fatal().Err(err).Msg("POSTGRES_REQUIRED=true: failed to open postgres driver")
		}
		log.Warn().Err(err).Msg("postgres: failed to open driver")
		return nil
	}
	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(15 * time.Minute)

	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		if required {
			log.Fatal().Err(err).Msg("POSTGRES_REQUIRED=true: postgres ping failed")
		}
		log.Warn().Err(err).Msg("postgres: ping failed; continuing without persistence")
		return nil
	}

	const ddl = `
CREATE TABLE IF NOT EXISTS hetu_snapshots (
	key TEXT PRIMARY KEY,
	payload JSONB NOT NULL,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE TABLE IF NOT EXISTS audit_log (
	id BIGSERIAL PRIMARY KEY,
	actor TEXT NOT NULL DEFAULT 'system',
	action TEXT NOT NULL,
	resource TEXT NOT NULL,
	details JSONB NOT NULL DEFAULT '{}'::jsonb,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_audit_log_created_at ON audit_log (created_at DESC);
CREATE TABLE IF NOT EXISTS incidents (
	id BIGINT PRIMARY KEY,
	cluster_id TEXT NOT NULL,
	severity TEXT NOT NULL,
	status TEXT NOT NULL,
	summary TEXT NOT NULL DEFAULT '',
	payload JSONB NOT NULL,
	detected_at TIMESTAMPTZ NOT NULL,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_incidents_status_severity ON incidents (status, severity);
CREATE TABLE IF NOT EXISTS error_groups (
	fingerprint TEXT PRIMARY KEY,
	id BIGINT NOT NULL,
	severity TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'open',
	payload JSONB NOT NULL,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_error_groups_status ON error_groups (status);
CREATE TABLE IF NOT EXISTS rca_reports (
	id BIGINT PRIMARY KEY,
	incident_id BIGINT NOT NULL,
	confidence DOUBLE PRECISION NOT NULL DEFAULT 0,
	payload JSONB NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_rca_reports_incident_id ON rca_reports (incident_id);
CREATE TABLE IF NOT EXISTS chat_messages (
	id BIGSERIAL PRIMARY KEY,
	conversation_id TEXT NOT NULL,
	role TEXT NOT NULL,
	content TEXT NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_chat_messages_conv ON chat_messages (conversation_id, created_at);`
	if _, err := db.ExecContext(pingCtx, ddl); err != nil {
		log.Warn().Err(err).Msg("postgres: schema migration failed")
		_ = db.Close()
		return nil
	}

	log.Info().Msg("PostgreSQL persistence enabled (hetu_snapshots ready)")
	return &PGPersister{db: db, lastOK: true, lastAt: time.Now().UTC()}
}

func (p *PGPersister) Close() {
	if p != nil && p.db != nil {
		_ = p.db.Close()
	}
}

func (p *PGPersister) SaveJSON(ctx context.Context, key string, val any) error {
	if p == nil || p.db == nil {
		return nil
	}
	raw, err := json.Marshal(val)
	if err != nil {
		return err
	}
	_, err = p.db.ExecContext(ctx, `
INSERT INTO hetu_snapshots (key, payload, updated_at)
VALUES ($1, $2::jsonb, NOW())
ON CONFLICT (key) DO UPDATE SET payload = EXCLUDED.payload, updated_at = NOW();`,
		key, string(raw),
	)
	p.mu.Lock()
	p.lastOK = err == nil
	p.lastAt = time.Now().UTC()
	p.mu.Unlock()
	return err
}

func (p *PGPersister) LoadJSON(ctx context.Context, key string, dest any) (bool, error) {
	if p == nil || p.db == nil {
		return false, nil
	}
	var raw []byte
	err := p.db.QueryRowContext(ctx, `SELECT payload FROM hetu_snapshots WHERE key = $1`, key).Scan(&raw)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(raw, dest); err != nil {
		return false, err
	}
	return true, nil
}

func (p *PGPersister) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/storage/status", func(w http.ResponseWriter, _ *http.Request) {
		if p == nil {
			writeJSON(w, map[string]any{"backend": "memory", "connected": false})
			return
		}
		p.mu.RLock()
		ok, at := p.lastOK, p.lastAt
		p.mu.RUnlock()
		writeJSON(w, map[string]any{
			"backend":    "postgres",
			"connected":  ok,
			"lastSyncAt": at,
		})
	})

	mux.HandleFunc("GET /api/v1/audit", func(w http.ResponseWriter, r *http.Request) {
		if p == nil || p.db == nil {
			writeJSON(w, map[string]any{"entries": []any{}, "backend": "memory"})
			return
		}
		rows, err := p.db.QueryContext(r.Context(), `
SELECT id, actor, action, resource, details, created_at
FROM audit_log ORDER BY created_at DESC LIMIT 100`)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			writeJSON(w, map[string]any{"error": map[string]any{"code": "db_error", "message": err.Error()}})
			return
		}
		defer rows.Close()
		entries := make([]map[string]any, 0)
		for rows.Next() {
			var id int64
			var actor, action, resource string
			var details []byte
			var createdAt time.Time
			if err := rows.Scan(&id, &actor, &action, &resource, &details, &createdAt); err != nil {
				continue
			}
			entries = append(entries, map[string]any{
				"id":        id,
				"actor":     actor,
				"action":    action,
				"resource":  resource,
				"details":   json.RawMessage(details),
				"createdAt": createdAt,
			})
		}
		writeJSON(w, map[string]any{"entries": entries, "backend": "postgres"})
	})
}

func (p *PGPersister) RecordAudit(ctx context.Context, actor, action, resource string, details map[string]any) {
	if p == nil || p.db == nil {
		return
	}
	raw, _ := json.Marshal(details)
	_, err := p.db.ExecContext(ctx, `INSERT INTO audit_log (actor, action, resource, details) VALUES ($1, $2, $3, $4::jsonb)`,
		actor, action, resource, string(raw))
	if err != nil {
		log.Warn().Err(err).Str("action", action).Msg("postgres: failed to write audit_log")
	}
}

func (p *PGPersister) RestoreAll(ctx context.Context, a *Analyzer) {
	if p == nil || a == nil {
		return
	}
	if a.correlator != nil {
		var incidents map[int64]*Incident
		if ok, err := p.LoadJSON(ctx, "incidents", &incidents); err == nil && ok && len(incidents) > 0 {
			a.correlator.mu.Lock()
			var maxID int64
			for id, inc := range incidents {
				a.correlator.incidents[id] = inc
				if id > maxID {
					maxID = id
				}
			}
			if maxID >= a.correlator.nextID {
				a.correlator.nextID = maxID + 1
			}
			a.correlator.mu.Unlock()
			log.Info().Int("count", len(incidents)).Msg("postgres: restored incidents")
		}
	}
	if a.errorAggregator != nil {
		var groups map[string]*ErrorGroup
		if ok, err := p.LoadJSON(ctx, "error_groups", &groups); err == nil && ok && len(groups) > 0 {
			a.errorAggregator.mu.Lock()
			var maxID int64
			for fp, g := range groups {
				a.errorAggregator.groups[fp] = g
				if g.ID > maxID {
					maxID = g.ID
				}
			}
			if maxID >= a.errorAggregator.nextID {
				a.errorAggregator.nextID = maxID + 1
			}
			a.errorAggregator.mu.Unlock()
			log.Info().Int("count", len(groups)).Msg("postgres: restored error groups")
		}
	}
	if a.rcaEngine != nil {
		var reports map[int64]*RCAReport
		if ok, err := p.LoadJSON(ctx, "rca_reports", &reports); err == nil && ok && len(reports) > 0 {
			a.rcaEngine.mu.Lock()
			var maxID int64
			for id, r := range reports {
				a.rcaEngine.reports[id] = r
				if r.ID > maxID {
					maxID = r.ID
				}
			}
			if maxID >= a.rcaEngine.nextID {
				a.rcaEngine.nextID = maxID + 1
			}
			a.rcaEngine.mu.Unlock()
			log.Info().Int("count", len(reports)).Msg("postgres: restored RCA reports")
		}
	}
	if a.chatEngine != nil && a.chatEngine.store != nil {
		var convs map[string][]chatMsg
		if ok, err := p.LoadJSON(ctx, "chat_conversations", &convs); err == nil && ok && len(convs) > 0 {
			a.chatEngine.store.mu.Lock()
			for id, msgs := range convs {
				a.chatEngine.store.convs[id] = msgs
			}
			a.chatEngine.store.mu.Unlock()
			log.Info().Int("count", len(convs)).Msg("postgres: restored chat conversations")
		}
	}
	if a.multiCluster != nil {
		var clusters map[string]*ClusterRegistration
		if ok, err := p.LoadJSON(ctx, "multi_cluster", &clusters); err == nil && ok && len(clusters) > 0 {
			a.multiCluster.mu.Lock()
			for id, c := range clusters {
				a.multiCluster.clusters[id] = c
			}
			a.multiCluster.mu.Unlock()
			log.Info().Int("count", len(clusters)).Msg("postgres: restored multi-cluster registry")
		}
	}
}

func (p *PGPersister) SaveAll(ctx context.Context, a *Analyzer) {
	if p == nil || a == nil {
		return
	}
	saveCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if a.correlator != nil {
		a.correlator.mu.RLock()
		snap := make(map[int64]*Incident, len(a.correlator.incidents))
		for k, v := range a.correlator.incidents {
			snap[k] = v
		}
		a.correlator.mu.RUnlock()
		if err := p.SaveJSON(saveCtx, "incidents", snap); err != nil {
			log.Warn().Err(err).Msg("postgres: failed to save incidents")
		}
		for _, inc := range snap {
			if raw, err := json.Marshal(inc); err == nil {
				_, _ = p.db.ExecContext(saveCtx, `
INSERT INTO incidents (id, cluster_id, severity, status, summary, payload, detected_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, NOW())
ON CONFLICT (id) DO UPDATE SET severity = EXCLUDED.severity, status = EXCLUDED.status, summary = EXCLUDED.summary, payload = EXCLUDED.payload, updated_at = NOW();`,
					inc.ID, inc.ClusterID, inc.Severity, inc.Status, inc.Summary, string(raw), inc.DetectedAt)
			}
		}
	}
	if a.errorAggregator != nil {
		a.errorAggregator.mu.RLock()
		snap := make(map[string]*ErrorGroup, len(a.errorAggregator.groups))
		for k, v := range a.errorAggregator.groups {
			snap[k] = v
		}
		a.errorAggregator.mu.RUnlock()
		if err := p.SaveJSON(saveCtx, "error_groups", snap); err != nil {
			log.Warn().Err(err).Msg("postgres: failed to save error groups")
		}
		for fp, g := range snap {
			if raw, err := json.Marshal(g); err == nil {
				_, _ = p.db.ExecContext(saveCtx, `
INSERT INTO error_groups (fingerprint, id, severity, status, payload, updated_at)
VALUES ($1, $2, $3, $4, $5::jsonb, NOW())
ON CONFLICT (fingerprint) DO UPDATE SET severity = EXCLUDED.severity, status = EXCLUDED.status, payload = EXCLUDED.payload, updated_at = NOW();`,
					fp, g.ID, g.Level, g.Status, string(raw))
			}
		}
	}
	if a.rcaEngine != nil {
		a.rcaEngine.mu.RLock()
		snap := make(map[int64]*RCAReport, len(a.rcaEngine.reports))
		for k, v := range a.rcaEngine.reports {
			snap[k] = v
		}
		a.rcaEngine.mu.RUnlock()
		if err := p.SaveJSON(saveCtx, "rca_reports", snap); err != nil {
			log.Warn().Err(err).Msg("postgres: failed to save rca reports")
		}
		for _, r := range snap {
			if raw, err := json.Marshal(r); err == nil {
				_, _ = p.db.ExecContext(saveCtx, `
INSERT INTO rca_reports (id, incident_id, confidence, payload, created_at)
VALUES ($1, $2, $3, $4::jsonb, $5)
ON CONFLICT (id) DO UPDATE SET confidence = EXCLUDED.confidence, payload = EXCLUDED.payload;`,
					r.ID, r.IncidentID, r.Confidence, string(raw), r.CreatedAt)
			}
		}
	}
	if a.chatEngine != nil && a.chatEngine.store != nil {
		a.chatEngine.store.mu.Lock()
		snap := make(map[string][]chatMsg, len(a.chatEngine.store.convs))
		for k, v := range a.chatEngine.store.convs {
			snap[k] = v
		}
		a.chatEngine.store.mu.Unlock()
		if err := p.SaveJSON(saveCtx, "chat_conversations", snap); err != nil {
			log.Warn().Err(err).Msg("postgres: failed to save chat conversations")
		}
	}
	if a.multiCluster != nil {
		a.multiCluster.mu.RLock()
		snap := make(map[string]*ClusterRegistration, len(a.multiCluster.clusters))
		for k, v := range a.multiCluster.clusters {
			snap[k] = v
		}
		a.multiCluster.mu.RUnlock()
		if err := p.SaveJSON(saveCtx, "multi_cluster", snap); err != nil {
			log.Warn().Err(err).Msg("postgres: failed to save multi-cluster registry")
		}
	}
}

func (p *PGPersister) StartLoop(ctx context.Context, a *Analyzer) {
	if p == nil || a == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(pgSnapshotInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				p.SaveAll(ctx, a)
			}
		}
	}()
}
