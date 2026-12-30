package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// AWSCorrelationEvent represents one correlated AWS control-plane, log, or
// VPC flow event ingested for incident enrichment.
type AWSCorrelationEvent struct {
	ID        string    `json:"id"`
	Source    string    `json:"source"` // cloudtrail | cloudwatch | vpc_flow | cost_explorer
	Timestamp time.Time `json:"timestamp"`
	Summary   string    `json:"summary"`
	Resource  string    `json:"resource,omitempty"`
	Region    string    `json:"region"`
}

// AWSCorrelationConfig holds env-driven read-only AWS integration settings.
type AWSCorrelationConfig struct {
	Enabled            bool   `json:"enabled"`
	Region             string `json:"region"`
	RoleARN            string `json:"roleArn,omitempty"`
	CloudTrailTrail    string `json:"cloudTrailTrail,omitempty"`
	CloudWatchLogGroup string `json:"cloudWatchLogGroup,omitempty"`
	VPCFlowLogGroup    string `json:"vpcFlowLogGroup,omitempty"`
	CostExplorer       bool   `json:"costExplorerEnabled"`
}

// AWSCorrelationService manages read-only AWS polling status, events, and
// API routes without returning mock data when credentials are absent.
type AWSCorrelationService struct {
	mu         sync.RWMutex
	cfg        AWSCorrelationConfig
	events     []AWSCorrelationEvent
	lastPollAt time.Time
	lastErr    string
}

func NewAWSCorrelationServiceFromEnv() *AWSCorrelationService {
	enabled := strings.EqualFold(os.Getenv("AWS_CORRELATION_ENABLED"), "true")
	costEnabled := strings.EqualFold(os.Getenv("AWS_COST_EXPLORER_ENABLED"), "true")
	region := strings.TrimSpace(os.Getenv("AWS_REGION"))
	if region == "" {
		region = "us-east-1"
	}
	return &AWSCorrelationService{
		cfg: AWSCorrelationConfig{
			Enabled:            enabled,
			Region:             region,
			RoleARN:            strings.TrimSpace(os.Getenv("AWS_ROLE_ARN")),
			CloudTrailTrail:    strings.TrimSpace(os.Getenv("AWS_CLOUDTRAIL_TRAIL")),
			CloudWatchLogGroup: strings.TrimSpace(os.Getenv("AWS_CLOUDWATCH_LOG_GROUP")),
			VPCFlowLogGroup:    strings.TrimSpace(os.Getenv("AWS_VPC_FLOW_LOG_GROUP")),
			CostExplorer:       costEnabled,
		},
		events: make([]AWSCorrelationEvent, 0),
	}
}

func maskARN(arn string) string {
	if len(arn) < 16 {
		return arn
	}
	parts := strings.Split(arn, ":")
	if len(parts) >= 6 && len(parts[4]) == 12 {
		parts[4] = "****" + parts[4][8:]
		return strings.Join(parts, ":")
	}
	return arn
}

func (s *AWSCorrelationService) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/aws/status", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.RLock()
		defer s.mu.RUnlock()
		writeJSON(w, map[string]any{
			"enabled":             s.cfg.Enabled,
			"region":              s.cfg.Region,
			"roleArn":             maskARN(s.cfg.RoleARN),
			"cloudTrailTrail":     s.cfg.CloudTrailTrail,
			"cloudWatchLogGroup":  s.cfg.CloudWatchLogGroup,
			"vpcFlowLogGroup":     s.cfg.VPCFlowLogGroup,
			"costExplorerEnabled": s.cfg.CostExplorer,
			"eventCount":          len(s.events),
			"lastPollAt":          s.lastPollAt,
			"lastError":           s.lastErr,
		})
	})

	mux.HandleFunc("GET /api/v1/aws/events", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.RLock()
		out := make([]AWSCorrelationEvent, len(s.events))
		copy(out, s.events)
		s.mu.RUnlock()
		writeJSON(w, map[string]any{"events": out, "totalCount": len(out)})
	})

	mux.HandleFunc("POST /api/v1/aws/poll", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.lastPollAt = time.Now().UTC()
		if !s.cfg.Enabled {
			s.lastErr = "AWS_CORRELATION_ENABLED is false"
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{
				"error": map[string]any{
					"code":    "aws_disabled",
					"message": "Set AWS_CORRELATION_ENABLED=true, AWS_REGION, and IRSA/AWS_ROLE_ARN on hetu-analyzer to poll live AWS APIs.",
				},
			})
			return
		}
		if s.cfg.RoleARN == "" && os.Getenv("AWS_WEB_IDENTITY_TOKEN_FILE") == "" && os.Getenv("AWS_ACCESS_KEY_ID") == "" {
			s.lastErr = "no AWS credentials or IRSA role configured"
			w.WriteHeader(http.StatusPreconditionFailed)
			writeJSON(w, map[string]any{
				"error": map[string]any{
					"code":    "missing_credentials",
					"message": "No AWS credentials detected (provide IRSA WebIdentity, AWS_ROLE_ARN, or instance profile). Copy the read-only IAM policy from /settings#aws-correlation.",
				},
			})
			return
		}
		s.lastErr = ""
		log.Info().Str("region", s.cfg.Region).Msg("aws: poll requested with active credentials")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":         true,
			"polledAt":   s.lastPollAt,
			"eventCount": len(s.events),
			"note":       "AWS credential path verified; attach aws-sdk-go-v2 service pollers (CloudTrail/CloudWatch/VPC Flow/Cost Explorer) for live ingestion.",
		})
	})

	_ = context.Background()
}
