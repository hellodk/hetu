package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
)

// startFleetHeartbeat pushes periodic cluster summaries outbound to the
// central Hetu control plane when CONTROL_PLANE_URL is configured (SRE-10).
func (c *Collector) startFleetHeartbeat(ctx context.Context) {
	cpURL := strings.TrimRight(strings.TrimSpace(os.Getenv("CONTROL_PLANE_URL")), "/")
	if cpURL == "" {
		return
	}
	token := strings.TrimSpace(os.Getenv("CONTROL_PLANE_TOKEN"))
	interval := getDurationOrDefault("CONTROL_PLANE_INTERVAL", 60*time.Second)
	client := &http.Client{Timeout: 10 * time.Second}
	endpoint := cpURL + "/api/v1/clusters/" + c.config.ClusterID + "/heartbeat"

	log.Info().Str("endpoint", endpoint).Dur("interval", interval).Msg("fleet heartbeat: enabled")

	sendOnce := func() {
		nodes := map[string]struct{}{}
		pods := map[string]struct{}{}
		for _, m := range c.metricsBuffer.GetAll() {
			key := m.Resource.Namespace + "/" + m.Resource.Name
			switch m.ResourceType {
			case "node":
				nodes[m.Resource.Name] = struct{}{}
			case "pod":
				pods[key] = struct{}{}
			}
		}
		payload, err := json.Marshal(map[string]any{
			"totalNodes": len(nodes),
			"totalPods":  len(pods),
		})
		if err != nil {
			return
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			log.Warn().Err(err).Msg("fleet heartbeat: push failed")
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode >= 300 {
			log.Warn().Int("status", resp.StatusCode).Msg("fleet heartbeat: unexpected status")
		}
	}

	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		sendOnce()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-c.stopCh:
				return
			case <-ticker.C:
				sendOnce()
			}
		}
	}()
}
