package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

var validClickHouseDBRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

func isValidClickHouseDB(name string) bool {
	return validClickHouseDBRe.MatchString(name)
}

// ClickHouseAnalytics provides a lightweight HTTP-based ClickHouse client for
// high-volume error and LB-log analytics without requiring extra heavy driver
// dependencies in the analyzer binary (SRE-01).
type ClickHouseAnalytics struct {
	endpoint string
	database string
	user     string
	password string
	client   *http.Client

	mu     sync.RWMutex
	lastOK bool
	lastAt time.Time
}

// OpenClickHouseAnalyticsFromEnv connects to CLICKHOUSE_URL when set, verifies
// /ping, and ensures MergeTree tables exist. Returns nil when unconfigured,
// invalid, or unreachable.
func OpenClickHouseAnalyticsFromEnv(ctx context.Context) *ClickHouseAnalytics {
	endpoint := strings.TrimRight(strings.TrimSpace(os.Getenv("CLICKHOUSE_URL")), "/")
	if endpoint == "" {
		return nil
	}
	db := strings.TrimSpace(os.Getenv("CLICKHOUSE_DB"))
	if db == "" {
		db = "hetu"
	}
	if !isValidClickHouseDB(db) {
		log.Error().Str("database", db).Msg("clickhouse: invalid CLICKHOUSE_DB identifier; refusing to connect")
		return nil
	}
	ch := &ClickHouseAnalytics{
		endpoint: endpoint,
		database: db,
		user:     strings.TrimSpace(os.Getenv("CLICKHOUSE_USER")),
		password: strings.TrimSpace(os.Getenv("CLICKHOUSE_PASSWORD")),
		client:   &http.Client{Timeout: 8 * time.Second},
	}

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := ch.Ping(pingCtx); err != nil {
		log.Warn().Err(err).Str("endpoint", endpoint).Msg("clickhouse: ping failed; continuing without analytics store")
		return nil
	}
	if err := ch.EnsureSchema(ctx); err != nil {
		log.Warn().Err(err).Msg("clickhouse: schema bootstrap failed; disabling analytics store")
		return nil
	}
	log.Info().Str("endpoint", endpoint).Str("database", db).Msg("clickhouse: analytics store connected")
	return ch
}

func (c *ClickHouseAnalytics) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint+"/ping", nil)
	if err != nil {
		return err
	}
	if c.user != "" {
		req.SetBasicAuth(c.user, c.password)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		c.setHealth(false)
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		c.setHealth(false)
		return fmt.Errorf("clickhouse ping returned %d", resp.StatusCode)
	}
	c.setHealth(true)
	return nil
}

func (c *ClickHouseAnalytics) EnsureSchema(ctx context.Context) error {
	if !isValidClickHouseDB(c.database) {
		return fmt.Errorf("invalid clickhouse database identifier %q", c.database)
	}
	queries := []string{
		fmt.Sprintf("CREATE DATABASE IF NOT EXISTS %s", c.database),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s.hetu_error_events (
			ts DateTime64(3),
			cluster String,
			namespace String,
			pod String,
			service String,
			level String,
			reason String,
			fingerprint String,
			message String
		) ENGINE = MergeTree() ORDER BY (namespace, fingerprint, ts) TTL toDateTime(ts) + INTERVAL 30 DAY`, c.database),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s.hetu_lb_logs (
			ts DateTime64(3),
			cluster String,
			lb_name String,
			lb_type String,
			method String,
			path String,
			status_code UInt16,
			latency_ms Float64
		) ENGINE = MergeTree() ORDER BY (lb_name, ts) TTL toDateTime(ts) + INTERVAL 14 DAY`, c.database),
	}
	for _, q := range queries {
		if err := c.exec(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

func (c *ClickHouseAnalytics) InsertErrorEvent(ctx context.Context, cluster string, evt IngestEvent) error {
	if !isValidClickHouseDB(c.database) {
		return fmt.Errorf("invalid clickhouse database identifier %q", c.database)
	}
	row := map[string]any{
		"ts":          evt.Timestamp.UTC().Format("2006-01-02 15:04:05.000"),
		"cluster":     cluster,
		"namespace":   evt.Namespace,
		"pod":         evt.Pod,
		"service":     evt.Service,
		"level":       evt.Level,
		"reason":      evt.Reason,
		"fingerprint": evt.Fingerprint,
		"message":     evt.Message,
	}
	b, err := json.Marshal(row)
	if err != nil {
		return err
	}
	q := fmt.Sprintf("INSERT INTO %s.hetu_error_events FORMAT JSONEachRow", c.database)
	return c.execWithBody(ctx, q, append(b, '\n'))
}

// StartErrorIngestSink launches a single bounded background worker that writes
// ingested error events to ClickHouse asynchronously so ErrorAggregator.Ingest
// never blocks on network latency or spawns unbounded goroutines.
func (c *ClickHouseAnalytics) StartErrorIngestSink(ctx context.Context, cluster string, bufSize int) func(IngestEvent) {
	if bufSize <= 0 {
		bufSize = 512
	}
	ch := make(chan IngestEvent, bufSize)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case evt := <-ch:
				wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				if err := c.InsertErrorEvent(wctx, cluster, evt); err != nil {
					log.Warn().Err(err).Str("fingerprint", evt.Fingerprint).Msg("clickhouse: async error event insert failed")
				}
				cancel()
			}
		}
	}()
	return func(evt IngestEvent) {
		select {
		case ch <- evt:
		default:
			log.Warn().Str("fingerprint", evt.Fingerprint).Msg("clickhouse: error ingest buffer full; dropping event")
		}
	}
}

func (c *ClickHouseAnalytics) exec(ctx context.Context, query string) error {
	return c.execWithBody(ctx, query, nil)
}

func (c *ClickHouseAnalytics) execWithBody(ctx context.Context, query string, body []byte) error {
	var rdr io.Reader = strings.NewReader(query)
	targetURL := c.endpoint + "/"
	if len(body) > 0 {
		rdr = bytes.NewReader(body)
		targetURL = c.endpoint + "/?query=" + url.QueryEscape(query)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, rdr)
	if err != nil {
		return err
	}
	if c.user != "" {
		req.SetBasicAuth(c.user, c.password)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		c.setHealth(false)
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		c.setHealth(false)
		return fmt.Errorf("clickhouse error %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	c.setHealth(true)
	return nil
}

func (c *ClickHouseAnalytics) setHealth(ok bool) {
	c.mu.Lock()
	c.lastOK = ok
	c.lastAt = time.Now().UTC()
	c.mu.Unlock()
}

func (c *ClickHouseAnalytics) QueryRecentErrorCounts(ctx context.Context, limit int) ([]map[string]any, error) {
	if !isValidClickHouseDB(c.database) {
		return nil, fmt.Errorf("invalid clickhouse database identifier %q", c.database)
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := fmt.Sprintf("SELECT namespace, reason, fingerprint, count() AS cnt FROM %s.hetu_error_events GROUP BY namespace, reason, fingerprint ORDER BY cnt DESC LIMIT %d FORMAT JSON", c.database, limit)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+"/?query="+url.QueryEscape(q), nil)
	if err != nil {
		return nil, err
	}
	if c.user != "" {
		req.SetBasicAuth(c.user, c.password)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		c.setHealth(false)
		return nil, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		c.setHealth(false)
		return nil, fmt.Errorf("clickhouse query error %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	c.setHealth(true)
	return out.Data, nil
}

func (a *Analyzer) handleStorageErrors(w http.ResponseWriter, r *http.Request) {
	if a.chAnalytics == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "clickhouse_unconfigured", "CLICKHOUSE_URL is not configured or reachable")
		return
	}
	rows, err := a.chAnalytics.QueryRecentErrorCounts(r.Context(), 50)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "clickhouse_query_failed", err.Error())
		return
	}
	writeJSON(w, map[string]any{"rows": rows, "totalCount": len(rows)})
}

func (a *Analyzer) handleStorageStatus(w http.ResponseWriter, r *http.Request) {
	chConnected := a.chAnalytics != nil
	var chOK bool
	var chLastAt time.Time
	var chDB string
	if a.chAnalytics != nil {
		a.chAnalytics.mu.RLock()
		chOK = a.chAnalytics.lastOK
		chLastAt = a.chAnalytics.lastAt
		chDB = a.chAnalytics.database
		a.chAnalytics.mu.RUnlock()
	}

	pgBackend := "memory"
	var pgOK bool
	var pgLastAt time.Time
	if a.pgPersister != nil {
		pgBackend = "postgres"
		a.pgPersister.mu.RLock()
		pgOK, pgLastAt = a.pgPersister.lastOK, a.pgPersister.lastAt
		a.pgPersister.mu.RUnlock()
	}

	writeJSON(w, map[string]any{
		"backend":    pgBackend,
		"connected":  pgOK,
		"lastSyncAt": pgLastAt,
		"postgres": map[string]any{
			"connected": a.pgPersister != nil,
			"healthy":   pgOK,
			"required":  os.Getenv("POSTGRES_REQUIRED") == "true",
		},
		"clickhouse": map[string]any{
			"connected": chConnected,
			"healthy":   chOK,
			"database":  chDB,
			"lastCheck": chLastAt,
		},
	})
}
