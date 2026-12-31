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
	Action      string `json:"action"` // ACCEPT | REJECT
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
	if err != nil {
		return nil, fmt.Errorf("invalid version: %w", err)
	}
	parseInt := func(s string) int {
		n, _ := strconv.Atoi(s)
		return n
	}
	parseInt64 := func(s string) int64 {
		n, _ := strconv.ParseInt(s, 10, 64)
		return n
	}
	return &VPCFlowRecord{
		Version:     ver,
		AccountID:   fields[1],
		InterfaceID: fields[2],
		SrcAddr:     fields[3],
		DstAddr:     fields[4],
		SrcPort:     parseInt(fields[5]),
		DstPort:     parseInt(fields[6]),
		Protocol:    parseInt(fields[7]),
		Packets:     parseInt64(fields[8]),
		Bytes:       parseInt64(fields[9]),
		Start:       parseInt64(fields[10]),
		End:         parseInt64(fields[11]),
		Action:      strings.ToUpper(fields[12]),
		LogStatus:   fields[13],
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

// CorrelateFlowWithPods enriches flow records with source/destination pod names.
func CorrelateFlowWithPods(records []VPCFlowRecord, podIPMap map[string]string) []VPCFlowRecord {
	out := make([]VPCFlowRecord, len(records))
	for i, r := range records {
		r.SrcPod = podIPMap[r.SrcAddr]
		r.DstPod = podIPMap[r.DstAddr]
		out[i] = r
	}
	return out
}

func (n *AWSNetworkAnalyzer) IngestFlowLines(lines []string, podIPMap map[string]string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	ingested := 0
	for _, line := range lines {
		rec, err := ParseVPCFlowLogLine(line)
		if err != nil {
			continue
		}
		if podIPMap != nil {
			rec.SrcPod = podIPMap[rec.SrcAddr]
			rec.DstPod = podIPMap[rec.DstAddr]
		}
		n.flows = append(n.flows, *rec)
		ingested++
	}
	if len(n.flows) > n.maxEntries {
		n.flows = n.flows[len(n.flows)-n.maxEntries:]
	}
	return ingested
}

func (n *AWSNetworkAnalyzer) IngestCloudTrail(events []CloudTrailEvent) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.trail = append(n.trail, events...)
	if len(n.trail) > n.maxEntries {
		n.trail = n.trail[len(n.trail)-n.maxEntries:]
	}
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

func (n *AWSNetworkAnalyzer) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/aws/flowlogs/ingest", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Lines  []string          `json:"lines"`
			PodIPs map[string]string `json:"podIps"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		count := n.IngestFlowLines(req.Lines, req.PodIPs)
		writeJSON(w, map[string]any{"ingested": count})
	})

	mux.HandleFunc("POST /api/v1/aws/cloudtrail/ingest", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Records []json.RawMessage `json:"records"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		parsed := make([]CloudTrailEvent, 0, len(req.Records))
		for _, raw := range req.Records {
			if ev, err := ParseCloudTrailEvent(raw); err == nil {
				parsed = append(parsed, *ev)
			}
		}
		n.IngestCloudTrail(parsed)
		writeJSON(w, map[string]any{"ingested": len(parsed)})
	})

	mux.HandleFunc("GET /api/v1/aws/network/summary", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, n.Summary())
	})
}
