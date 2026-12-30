package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// AlertDispatcher sends outbound incident notifications to configured
// Slack and/or generic JSON webhooks.
type AlertDispatcher struct {
	mu         sync.RWMutex
	webhookURL string
	slackURL   string
	client     *http.Client
	lastSentAt time.Time
	lastErr    string
}

func NewAlertDispatcherFromEnv() *AlertDispatcher {
	return &AlertDispatcher{
		webhookURL: strings.TrimSpace(os.Getenv("ALERT_WEBHOOK_URL")),
		slackURL:   strings.TrimSpace(os.Getenv("SLACK_WEBHOOK_URL")),
		client:     &http.Client{Timeout: 8 * time.Second},
	}
}

func (d *AlertDispatcher) Configured() bool {
	if d == nil {
		return false
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.webhookURL != "" || d.slackURL != ""
}

func (d *AlertDispatcher) Dispatch(ctx context.Context, severity, title, summary string) error {
	if !d.Configured() {
		return nil
	}
	d.mu.RLock()
	webhook, slack := d.webhookURL, d.slackURL
	d.mu.RUnlock()

	var firstErr error
	if webhook != "" {
		payload, _ := json.Marshal(map[string]any{
			"source":    "hetu",
			"severity":  severity,
			"title":     title,
			"summary":   summary,
			"timestamp": time.Now().UTC().Format(time.RFC3339),
		})
		if err := d.postJSON(ctx, webhook, payload); err != nil {
			firstErr = err
		}
	}
	if slack != "" {
		payload, _ := json.Marshal(map[string]any{
			"text": fmt.Sprintf("*[Hetu %s]* %s\n%s", strings.ToUpper(severity), title, summary),
		})
		if err := d.postJSON(ctx, slack, payload); err != nil && firstErr == nil {
			firstErr = err
		}
	}

	d.mu.Lock()
	d.lastSentAt = time.Now().UTC()
	if firstErr != nil {
		d.lastErr = firstErr.Error()
	} else {
		d.lastErr = ""
	}
	d.mu.Unlock()
	return firstErr
}

func (d *AlertDispatcher) postJSON(ctx context.Context, targetURL string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		log.Warn().Err(err).Str("url", targetURL).Msg("alerting: webhook delivery failed")
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func (d *AlertDispatcher) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/alerting/status", func(w http.ResponseWriter, _ *http.Request) {
		if d == nil {
			writeJSON(w, map[string]any{"configured": false, "webhookEnabled": false, "slackEnabled": false})
			return
		}
		d.mu.RLock()
		defer d.mu.RUnlock()
		writeJSON(w, map[string]any{
			"configured":     d.webhookURL != "" || d.slackURL != "",
			"webhookEnabled": d.webhookURL != "",
			"slackEnabled":   d.slackURL != "",
			"lastSentAt":     d.lastSentAt,
			"lastError":      d.lastErr,
		})
	})

	mux.HandleFunc("POST /api/v1/alerting/test", func(w http.ResponseWriter, r *http.Request) {
		if !d.Configured() {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": map[string]any{"code": "not_configured", "message": "Set ALERT_WEBHOOK_URL or SLACK_WEBHOOK_URL on hetu-analyzer"}})
			return
		}
		if err := d.Dispatch(r.Context(), "info", "Hetu test alert", "Outbound alerting pipeline is connected."); err != nil {
			w.WriteHeader(http.StatusBadGateway)
			writeJSON(w, map[string]any{"error": map[string]any{"code": "delivery_failed", "message": err.Error()}})
			return
		}
		writeJSON(w, map[string]any{"ok": true})
	})
}
