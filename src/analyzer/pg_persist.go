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
// Returns nil (no-op) when DATABASE_URL is empty.
func OpenPGPersisterFromEnv(ctx context.Context) *PGPersister {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Info().Msg("DATABASE_URL not set; analyzer state will be in-memory only")
		return nil
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		log.Warn().Err(err).Msg("postgres: failed to open driver")
		return nil
	}
	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(15 * time.Minute)

	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		log.Warn().Err(err).Msg("postgres: ping failed; continuing without persistence")
		_ = db.Close()
		return nil
	}

	const ddl = `
CREATE TABLE IF NOT EXISTS hetu_snapshots (
	key TEXT PRIMARY KEY,
	payload JSONB NOT NULL,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);`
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
