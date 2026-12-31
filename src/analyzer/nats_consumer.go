package main

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/hellodk/hetu/pkg/bus"
	ucconfig "github.com/hellodk/hetu/pkg/config"
	"github.com/rs/zerolog/log"
)

// startNATSConsumers attaches durable JetStream consumers for pod-log error
// subjects so events published by the collector complete ingestion into
// ErrorAggregator with SourceID-based idempotency (SRE-02).
func (a *Analyzer) startNATSConsumers(ctx context.Context, cfg ucconfig.NATSConfig) {
	if !cfg.Enabled || a.errorAggregator == nil {
		return
	}

	b, err := bus.Connect(ctx, cfg)
	if err != nil {
		log.Warn().Err(err).Str("url", cfg.URL).Msg("nats consumer: unavailable; skipping log stream ingestion")
		return
	}
	defer b.Close()

	subjects := []string{"logs.error", "logs.warn", "logs.timeout", "logs.gc", "lb.request"}
	consumerName := fmt.Sprintf("hetu-analyzer-logs-%s", a.config.ClusterID)
	msgCh, cancel, err := b.Subscribe(ctx, consumerName, subjects)
	if err != nil {
		log.Warn().Err(err).Str("consumer", consumerName).Msg("nats consumer: subscribe failed")
		return
	}
	defer cancel()

	log.Info().Str("consumer", consumerName).Strs("subjects", subjects).Msg("nats consumer: started")

	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-msgCh:
			if !ok {
				return
			}
			if msg.Subject() == "lb.request" {
				if a.lbLogAggregator != nil {
					var rec struct {
						LBName       string    `json:"lbName"`
						LBType       string    `json:"lbType"`
						URLPattern   string    `json:"urlPattern"`
						HTTPMethod   string    `json:"httpMethod"`
						TargetGroup  string    `json:"targetGroup"`
						ELBStatus    int       `json:"elbStatus"`
						TargetStatus int       `json:"targetStatus"`
						TargetMs     float64   `json:"targetMs"`
						Timestamp    time.Time `json:"timestamp"`
					}
					if err := json.Unmarshal(msg.Data(), &rec); err != nil {
						log.Debug().Err(err).Msg("nats consumer: dropping malformed lb.request event")
					} else {
						if rec.Timestamp.IsZero() {
							rec.Timestamp = time.Now().UTC()
						}
						a.lbLogAggregator.Ingest(rec.LBName, rec.LBType, rec.URLPattern, rec.HTTPMethod, rec.TargetGroup, rec.ELBStatus, rec.TargetStatus, rec.TargetMs, rec.Timestamp)
					}
				}
				_ = msg.Ack()
				continue
			}
			var evt IngestEvent
			if err := json.Unmarshal(msg.Data(), &evt); err != nil {
				log.Debug().Err(err).Str("subject", msg.Subject()).Msg("nats consumer: dropping malformed log event")
				_ = msg.Ack()
				continue
			}
			if evt.Timestamp.IsZero() {
				evt.Timestamp = time.Now().UTC()
			}
			if evt.SourceID == "" {
				evt.SourceID = fmt.Sprintf("nats:%s:%s:%s:%s:%s",
					msg.Subject(), evt.Namespace, evt.Pod,
					evt.Timestamp.UTC().Format(time.RFC3339Nano), evt.Fingerprint)
			}
			a.errorAggregator.Ingest(evt)
			if err := msg.Ack(); err != nil {
				log.Debug().Err(err).Msg("nats consumer: ack failed")
			}
		}
	}
}
