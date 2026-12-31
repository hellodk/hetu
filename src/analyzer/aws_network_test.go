package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestParseVPCFlowLogLine(t *testing.T) {
	line := "2 123456789012 eni-0abc1234 10.0.1.10 10.0.2.20 54321 443 6 12 4096 1700000000 1700000060 REJECT OK"
	rec, err := ParseVPCFlowLogLine(line)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rec.InterfaceID != "eni-0abc1234" || rec.Action != "REJECT" || rec.DstPort != 443 || rec.Bytes != 4096 {
		t.Fatalf("unexpected flow record: %+v", rec)
	}
}

func TestParseCloudTrailEvent(t *testing.T) {
	raw := []byte(`{
		"eventTime": "2026-12-31T00:00:00Z",
		"eventSource": "ec2.amazonaws.com",
		"eventName": "RevokeSecurityGroupIngress",
		"awsRegion": "us-east-1",
		"sourceIPAddress": "10.0.0.10",
		"errorCode": "UnauthorizedOperation",
		"userIdentity": {"arn": "arn:aws:iam::123456789012:role/test"}
	}`)
	ev, err := ParseCloudTrailEvent(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ev.EventName != "RevokeSecurityGroupIngress" || ev.ErrorCode != "UnauthorizedOperation" {
		t.Fatalf("unexpected cloudtrail event: %+v", ev)
	}
}

func TestAWSNetworkAnalyzer_SummaryAndPodCorrelation(t *testing.T) {
	ana := NewAWSNetworkAnalyzer(100)
	lines := []string{
		"2 123456789012 eni-1 10.0.1.10 10.0.2.20 12345 8080 6 5 1000 1 2 REJECT OK",
		"2 123456789012 eni-1 10.0.1.10 10.0.2.30 12345 8080 6 5 1000 1 2 ACCEPT OK",
	}
	count := ana.IngestFlowLines(lines, map[string]string{
		"10.0.1.10": "prod/frontend-0",
		"10.0.2.20": "prod/payments-0",
	})
	if count != 2 {
		t.Fatalf("expected 2 ingested records, got %d", count)
	}
	ana.IngestCloudTrail([]CloudTrailEvent{
		{EventName: "AuthorizeSecurityGroupIngress", EventSource: "ec2.amazonaws.com", ErrorCode: "AccessDenied"},
	})
	sum := ana.Summary()
	if sum["rejectedCount"] != 1 || sum["acceptedCount"] != 1 || sum["cloudTrailError"] != 1 {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	byPod := sum["rejectedByPod"].(map[string]int)
	if byPod["prod/frontend-0"] != 1 || byPod["prod/payments-0"] != 1 {
		t.Fatalf("expected pod correlation in rejectedByPod, got %+v", byPod)
	}
}

func TestClickHouseAnalytics_PingAndInsert(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("Ok.\n"))
	}))
	defer srv.Close()

	ch := &ClickHouseAnalytics{
		endpoint: srv.URL,
		database: "hetu",
		client:   srv.Client(),
	}
	if err := ch.Ping(context.Background()); err != nil {
		t.Fatalf("expected ping ok, got %v", err)
	}
	if err := ch.InsertErrorEvent(context.Background(), "prod", IngestEvent{
		Timestamp:   time.Now(),
		Namespace:   "default",
		Pod:         "api-0",
		Service:     "api",
		Level:       "error",
		Reason:      "OOMKilled",
		Fingerprint: "OOMKilled/default/api-0",
		Message:     "oom",
	}); err != nil {
		t.Fatalf("expected insert ok, got %v", err)
	}
}
