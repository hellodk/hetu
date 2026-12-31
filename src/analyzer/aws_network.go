package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxAWSIngestBytes = 4 << 20 // 4 MiB request body limit
	maxAWSBatchItems  = 5000
)

// VPCFlowRecord represents a parsed AWS VPC Flow Log v2 record.
type VPCFlowRecord struct {
	Version     int    `json:"version"`
	AccountID   string `json:"accountId"`
	InterfaceID string `json:"interfaceId"`
	SrcAddr     string `json:"srcAddr"`
	DstAddr     string `json:"dstAddr"`
	SrcPort     int    `json:"srcPort"`
	DstPort     int    `json:"dstPort"`
	Protocol    int    `json:"protocol"`
	Packets     int64  `json:"packets"`
	Bytes       int64  `json:"bytes"`
	Start       int64  `json:"start"`
	End         int64  `json:"end"`
	Action      string `json:"action"` // ACCEPT | REJECT | -
	LogStatus   string `json:"logStatus"`
	SrcPod      string `json:"srcPod,omitempty"`
	DstPod      string `json:"dstPod,omitempty"`
}

// CloudTrailEvent represents a normalized AWS CloudTrail event summary.
type CloudTrailEvent struct {
	EventTime       string `json:"eventTime"`
	EventSource     string `json:"eventSource"`
	EventName       string `json:"eventName"`
	AWSRegion       string `json:"awsRegion"`
	SourceIPAddress string `json:"sourceIPAddress,omitempty"`
	PrincipalARN    string `json:"principalArn,omitempty"`
	ErrorCode       string `json:"errorCode,omitempty"`
	ErrorMessage    string `json:"errorMessage,omitempty"`
}

// AWSNetworkAnalyzer stores bounded VPC Flow Log and CloudTrail events and
// correlates ENI/IP traffic against Kubernetes pod IPs.
type AWSNetworkAnalyzer struct {
	mu         sync.RWMutex
	maxEntries int
	flows      []VPCFlowRecord
	trail      []CloudTrailEvent
}

func NewAWSNetworkAnalyzer(maxEntries int) *AWSNetworkAnalyzer {
	if maxEntries <= 0 {
		maxEntries = 5000
	}
	return &AWSNetworkAnalyzer{
		maxEntries: maxEntries,
		flows:      make([]VPCFlowRecord, 0),
		trail:      make([]CloudTrailEvent, 0),
	}
}

func parseOptionalInt(s string) (int, error) {
	if s == "-" {
		return 0, nil
	}
	return strconv.Atoi(s)
}

func parseOptionalInt64(s string) (int64, error) {
	if s == "-" {
		return 0, nil
	}
	return strconv.ParseInt(s, 10, 64)
}

// ParseVPCFlowLogLine parses a standard 14-field AWS VPC Flow Log v2 record.
func ParseVPCFlowLogLine(line string) (*VPCFlowRecord, error) {
	fields := strings.Fields(strings.TrimSpace(line))
	if len(fields) < 14 {
		return nil, fmt.Errorf("expected at least 14 fields, got %d", len(fields))
	}
	if fields[0] == "version" {
		return nil, fmt.Errorf("header line")
	}
	ver, err := strconv.Atoi(fields[0])
	if err != nil || ver < 2 {
		return nil, fmt.Errorf("invalid flow log version %q", fields[0])
	}
	srcPort, err := parseOptionalInt(fields[5])
	if err != nil {
		return nil, fmt.Errorf("invalid srcPort %q: %w", fields[5], err)
	}
	dstPort, err := parseOptionalInt(fields[6])
	if err != nil {
		return nil, fmt.Errorf("invalid dstPort %q: %w", fields[6], err)
	}
	proto, err := parseOptionalInt(fields[7])
	if err != nil {
		return nil, fmt.Errorf("invalid protocol %q: %w", fields[7], err)
	}
	packets, err := parseOptionalInt64(fields[8])
	if err != nil {
		return nil, fmt.Errorf("invalid packets %q: %w", fields[8], err)
	}
	byteCount, err := parseOptionalInt64(fields[9])
	if err != nil {
		return nil, fmt.Errorf("invalid bytes %q: %w", fields[9], err)
	}
	startTS, err := parseOptionalInt64(fields[10])
	if err != nil {
		return nil, fmt.Errorf("invalid start %q: %w", fields[10], err)
	}
	endTS, err := parseOptionalInt64(fields[11])
	if err != nil {
		return nil, fmt.Errorf("invalid end %q: %w", fields[11], err)
	}
	action := strings.ToUpper(fields[12])
	if action != "ACCEPT" && action != "REJECT" && action != "-" {
		return nil, fmt.Errorf("invalid action %q", fields[12])
	}
	logStatus := strings.ToUpper(fields[13])
	return &VPCFlowRecord{
		Version:     ver,
		AccountID:   fields[1],
		InterfaceID: fields[2],
		SrcAddr:     fields[3],
		DstAddr:     fields[4],
		SrcPort:     srcPort,
		DstPort:     dstPort,
		Protocol:    proto,
		Packets:     packets,
		Bytes:       byteCount,
		Start:       startTS,
		End:         endTS,
		Action:      action,
		LogStatus:   logStatus,
	}, nil
}

// ParseCloudTrailEvent decodes a single CloudTrail JSON event record.
func ParseCloudTrailEvent(raw []byte) (*CloudTrailEvent, error) {
	var payload struct {
		EventTime       string `json:"eventTime"`
		EventSource     string `json:"eventSource"`
		EventName       string `json:"eventName"`
		AWSRegion       string `json:"awsRegion"`
		SourceIPAddress string `json:"sourceIPAddress"`
		ErrorCode       string `json:"errorCode"`
		ErrorMessage    string `json:"errorMessage"`
		UserIdentity    struct {
			ARN string `json:"arn"`
		} `json:"userIdentity"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	if payload.EventName == "" || payload.EventSource == "" {
		return nil, fmt.Errorf("missing eventName or eventSource")
	}
	if payload.EventTime == "" {
		payload.EventTime = time.Now().UTC().Format(time.RFC3339)
	}
	return &CloudTrailEvent{
		EventTime:       payload.EventTime,
		EventSource:     payload.EventSource,
		EventName:       payload.EventName,
		AWSRegion:       payload.AWSRegion,
		SourceIPAddress: payload.SourceIPAddress,
		PrincipalARN:    payload.UserIdentity.ARN,
		ErrorCode:       payload.ErrorCode,
		ErrorMessage:    payload.ErrorMessage,
	}, nil
}

func trimSlice[T any](items []T, maxEntries int) []T {
	if len(items) <= maxEntries {
		return items
	}
	out := make([]T, maxEntries)
	copy(out, items[len(items)-maxEntries:])
	return out
}

func (n *AWSNetworkAnalyzer) IngestFlowLines(lines []string, podIPMap map[string]string) (int, int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	ingested := 0
	skipped := 0
	for _, line := range lines {
		rec, err := ParseVPCFlowLogLine(line)
		if err != nil {
			skipped++
			continue
		}
		if podIPMap != nil {
			rec.SrcPod = podIPMap[rec.SrcAddr]
			rec.DstPod = podIPMap[rec.DstAddr]
		}
		n.flows = append(n.flows, *rec)
		ingested++
	}
	n.flows = trimSlice(n.flows, n.maxEntries)
	return ingested, skipped
}

func (n *AWSNetworkAnalyzer) IngestCloudTrail(events []CloudTrailEvent) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.trail = append(n.trail, events...)
	n.trail = trimSlice(n.trail, n.maxEntries)
}

func (n *AWSNetworkAnalyzer) Summary() map[string]any {
	n.mu.RLock()
	defer n.mu.RUnlock()

	rejected := 0
	accepted := 0
	rejectedByENI := map[string]int{}
	rejectedByPod := map[string]int{}
	for _, f := range n.flows {
		if f.Action == "REJECT" {
			rejected++
			if f.InterfaceID != "" {
				rejectedByENI[f.InterfaceID]++
			}
			if f.SrcPod != "" {
				rejectedByPod[f.SrcPod]++
			}
			if f.DstPod != "" {
				rejectedByPod[f.DstPod]++
			}
		} else if f.Action == "ACCEPT" {
			accepted++
		}
	}

	trailErrors := 0
	for _, ev := range n.trail {
		if ev.ErrorCode != "" {
			trailErrors++
		}
	}

	return map[string]any{
		"flowLogCount":    len(n.flows),
		"acceptedCount":   accepted,
		"rejectedCount":   rejected,
		"rejectedByENI":   rejectedByENI,
		"rejectedByPod":   rejectedByPod,
		"cloudTrailCount": len(n.trail),
		"cloudTrailError": trailErrors,
	}
}

func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": message,
		},
	})
}

func (n *AWSNetworkAnalyzer) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/aws/flowlogs/ingest", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxAWSIngestBytes)
		var req struct {
			Lines  []string          `json:"lines"`
			PodIPs map[string]string `json:"podIps"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if len(req.Lines) > maxAWSBatchItems {
			writeJSONError(w, http.StatusBadRequest, "batch_too_large", fmt.Sprintf("max %d lines per request", maxAWSBatchItems))
			return
		}
		if len(req.PodIPs) > maxAWSBatchItems {
			writeJSONError(w, http.StatusBadRequest, "batch_too_large", fmt.Sprintf("max %d podIps per request", maxAWSBatchItems))
			return
		}
		ingested, skipped := n.IngestFlowLines(req.Lines, req.PodIPs)
		writeJSON(w, map[string]any{"ingested": ingested, "skipped": skipped})
	})

	mux.HandleFunc("POST /api/v1/aws/cloudtrail/ingest", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxAWSIngestBytes)
		var req struct {
			Records []json.RawMessage `json:"records"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if len(req.Records) > maxAWSBatchItems {
			writeJSONError(w, http.StatusBadRequest, "batch_too_large", fmt.Sprintf("max %d records per request", maxAWSBatchItems))
			return
		}
		parsed := make([]CloudTrailEvent, 0, len(req.Records))
		skipped := 0
		for _, raw := range req.Records {
			ev, err := ParseCloudTrailEvent(raw)
			if err != nil {
				skipped++
				continue
			}
			parsed = append(parsed, *ev)
		}
		n.IngestCloudTrail(parsed)
		writeJSON(w, map[string]any{"ingested": len(parsed), "skipped": skipped})
	})

	mux.HandleFunc("GET /api/v1/aws/network/summary", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, n.Summary())
	})
}
