package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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

	// NODATA line with '-' fields parses cleanly
	nodata := "2 123456789012 eni-0abc1234 - - - - - - - 1700000000 1700000060 - NODATA"
	rec2, err := ParseVPCFlowLogLine(nodata)
	if err != nil {
		t.Fatalf("unexpected error on NODATA line: %v", err)
	}
	if rec2.LogStatus != "NODATA" || rec2.Action != "-" {
		t.Fatalf("unexpected NODATA record: %+v", rec2)
	}

	// Header, short, and invalid action lines are rejected
	for _, bad := range []string{
		"version account-id interface-id srcaddr dstaddr srcport dstport protocol packets bytes start end action log-status",
		"2 123456789012 eni-short",
		"2 123456789012 eni-1 10.0.1.1 10.0.1.2 80 80 6 1 60 1 2 MAYBE OK",
		"2 123456789012 eni-1 10.0.1.1 10.0.1.2 notaport 80 6 1 60 1 2 ACCEPT OK",
	} {
		if _, err := ParseVPCFlowLogLine(bad); err == nil {
			t.Fatalf("expected error for invalid line %q", bad)
		}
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

	if _, err := ParseCloudTrailEvent([]byte(`{invalid`)); err == nil {
		t.Fatal("expected error for malformed JSON")
	}
	if _, err := ParseCloudTrailEvent([]byte(`{"eventSource":"ec2.amazonaws.com"}`)); err == nil {
		t.Fatal("expected error for missing eventName")
	}
}

func TestAWSNetworkAnalyzer_SummaryCorrelationAndEviction(t *testing.T) {
	ana := NewAWSNetworkAnalyzer(2)
	lines := []string{
		"header line skipped",
		"2 123456789012 eni-1 10.0.1.10 10.0.2.20 12345 8080 6 5 1000 1 2 REJECT OK",
		"2 123456789012 eni-1 10.0.1.10 10.0.2.30 12345 8080 6 5 1000 1 2 ACCEPT OK",
		"2 123456789012 eni-2 10.0.1.10 10.0.2.40 12345 8080 6 5 1000 1 2 REJECT OK",
	}
	ingested, skipped := ana.IngestFlowLines(lines, map[string]string{
		"10.0.1.10": "prod/frontend-0",
		"10.0.2.40": "prod/payments-0",
	})
	if ingested != 3 || skipped != 1 {
		t.Fatalf("expected ingested=3 skipped=1, got ingested=%d skipped=%d", ingested, skipped)
	}
	ana.IngestCloudTrail([]CloudTrailEvent{
		{EventName: "AuthorizeSecurityGroupIngress", EventSource: "ec2.amazonaws.com", ErrorCode: "AccessDenied"},
	})
	sum := ana.Summary()
	if sum["flowLogCount"] != 2 {
		t.Fatalf("expected eviction cap flowLogCount=2, got %v", sum["flowLogCount"])
	}
	if sum["rejectedCount"] != 1 || sum["acceptedCount"] != 1 || sum["cloudTrailError"] != 1 {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	byPod := sum["rejectedByPod"].(map[string]int)
	if byPod["prod/frontend-0"] != 1 || byPod["prod/payments-0"] != 1 {
		t.Fatalf("expected pod correlation in rejectedByPod, got %+v", byPod)
	}
}

func TestClickHouseDBValidation(t *testing.T) {
	for _, valid := range []string{"hetu", "hetu_prod", "_analytics_1"} {
		if !isValidClickHouseDB(valid) {
			t.Fatalf("expected %q to be valid", valid)
		}
	}
	for _, invalid := range []string{"", "hetu; DROP TABLE x", "1bad", "hetu-prod", "a.b"} {
		if isValidClickHouseDB(invalid) {
			t.Fatalf("expected %q to be rejected", invalid)
		}
	}
}

func TestClickHouseAnalytics_PingAndInsert(t *testing.T) {
	var gotPingAuth, gotInsertQuery bool
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "admin" || p != "secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/ping":
			if r.Method != http.MethodGet {
				http.Error(w, "bad method", http.StatusMethodNotAllowed)
				return
			}
			gotPingAuth = true
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("Ok.\n"))
		case "/":
			q := r.URL.Query().Get("query")
			if !strings.Contains(q, "INSERT INTO hetu.hetu_error_events FORMAT JSONEachRow") {
				http.Error(w, "bad query: "+q, http.StatusBadRequest)
				return
			}
			raw, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(raw, &gotBody); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			gotInsertQuery = true
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ch := &ClickHouseAnalytics{
		endpoint: srv.URL,
		database: "hetu",
		user:     "admin",
		password: "secret",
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
	if !gotPingAuth || !gotInsertQuery || gotBody["fingerprint"] != "OOMKilled/default/api-0" {
		t.Fatalf("unexpected request assertions: ping=%v insert=%v body=%+v", gotPingAuth, gotInsertQuery, gotBody)
	}
}
