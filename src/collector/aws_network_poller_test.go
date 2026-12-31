package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudtrail"
	cttypes "github.com/aws/aws-sdk-go-v2/service/cloudtrail/types"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

type fakeCWLogs struct {
	out *cloudwatchlogs.FilterLogEventsOutput
}

func (f *fakeCWLogs) FilterLogEvents(_ context.Context, _ *cloudwatchlogs.FilterLogEventsInput, _ ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.FilterLogEventsOutput, error) {
	return f.out, nil
}

type fakeS3Flows struct {
	keys    []string
	objects map[string][]byte
}

func (f *fakeS3Flows) ListObjectsV2(_ context.Context, _ *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	contents := make([]s3types.Object, 0, len(f.keys))
	for _, k := range f.keys {
		contents = append(contents, s3types.Object{Key: aws.String(k)})
	}
	return &s3.ListObjectsV2Output{Contents: contents}, nil
}

func (f *fakeS3Flows) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	data := f.objects[aws.ToString(in.Key)]
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(data))}, nil
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestAWSNetworkPoller_CloudWatchFlowLogs(t *testing.T) {
	var gotAuth string
	var gotPath string
	var gotPayload struct {
		Lines []string `json:"lines"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotPayload)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	sample := "2 123456789012 eni-abc 10.0.0.1 10.0.0.2 443 51234 6 10 840 1700000000 1700000060 ACCEPT OK"
	cw := &fakeCWLogs{
		out: &cloudwatchlogs.FilterLogEventsOutput{
			Events: []cwtypes.FilteredLogEvent{
				{Timestamp: aws.Int64(1700000001000), Message: aws.String("version account-id interface-id srcaddr")},
				{Timestamp: aws.Int64(1700000002000), Message: aws.String(sample)},
			},
		},
	}

	p := newAWSNetworkPoller(srv.URL, "tok-123", cw, nil)
	n, err := p.pollVPCFlowLogsCW(context.Background(), "/aws/vpc/flowlogs")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n != 1 || len(gotPayload.Lines) != 1 || gotPayload.Lines[0] != sample {
		t.Fatalf("expected 1 flow line forwarded, got n=%d lines=%v", n, gotPayload.Lines)
	}
	if gotPath != "/api/v1/aws/flowlogs/ingest" {
		t.Fatalf("unexpected path %q", gotPath)
	}
	if gotAuth != "Bearer tok-123" {
		t.Fatalf("unexpected auth header %q", gotAuth)
	}
}

func TestAWSNetworkPoller_S3FlowLogsAndCloudTrail(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	flowRaw := []byte("version account-id interface-id\n2 123456789012 eni-1 10.0.0.1 10.0.0.2 80 50000 6 1 60 1700000000 1700000010 REJECT OK\n")
	trailRaw := []byte(`{"Records":[{"eventTime":"2026-01-15T12:00:00Z","eventSource":"ec2.amazonaws.com","eventName":"RunInstances","awsRegion":"us-east-1"}]}`)

	s3Fake := &fakeS3Flows{
		keys: []string{"flows/2026/log.gz", "trail/2026/ct.json.gz"},
		objects: map[string][]byte{
			"flows/2026/log.gz":     gzipBytes(t, flowRaw),
			"trail/2026/ct.json.gz": gzipBytes(t, trailRaw),
		},
	}

	p := newAWSNetworkPoller(srv.URL, "", nil, s3Fake)

	// Poll flow logs (skip non-flow object by key in separate test slice).
	s3Fake.keys = []string{"flows/2026/log.gz"}
	nFlow, err := p.pollVPCFlowLogsS3(context.Background(), "my-bucket", "flows/")
	if err != nil || nFlow != 1 {
		t.Fatalf("expected 1 S3 flow line, got n=%d err=%v", nFlow, err)
	}
	// Second poll should skip already-seen key.
	nFlow2, err := p.pollVPCFlowLogsS3(context.Background(), "my-bucket", "flows/")
	if err != nil || nFlow2 != 0 {
		t.Fatalf("expected 0 duplicate S3 flow lines, got n=%d err=%v", nFlow2, err)
	}

	s3Fake.keys = []string{"trail/2026/ct.json.gz"}
	nTrail, err := p.pollCloudTrailS3(context.Background(), "my-bucket", "trail/")
	if err != nil || nTrail != 1 {
		t.Fatalf("expected 1 CloudTrail record, got n=%d err=%v", nTrail, err)
	}
	if len(paths) != 2 || paths[0] != "/api/v1/aws/flowlogs/ingest" || paths[1] != "/api/v1/aws/cloudtrail/ingest" {
		t.Fatalf("unexpected ingest paths: %v", paths)
	}
}

type fakeCloudTrailLookup struct {
	out *cloudtrail.LookupEventsOutput
}

func (f *fakeCloudTrailLookup) LookupEvents(_ context.Context, _ *cloudtrail.LookupEventsInput, _ ...func(*cloudtrail.Options)) (*cloudtrail.LookupEventsOutput, error) {
	return f.out, nil
}

func TestAWSNetworkPoller_CloudTrailLookupEvents(t *testing.T) {
	var gotPath string
	var got struct {
		Records []json.RawMessage `json:"records"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	evTime := time.Date(2026, 1, 15, 12, 5, 0, 0, time.UTC)
	evJSON := `{"eventTime":"2026-01-15T12:05:00Z","eventSource":"iam.amazonaws.com","eventName":"CreateRole","awsRegion":"us-east-1"}`
	p := newAWSNetworkPoller(srv.URL, "", nil, nil)
	p.trailClient = &fakeCloudTrailLookup{
		out: &cloudtrail.LookupEventsOutput{
			Events: []cttypes.Event{
				{EventTime: &evTime, CloudTrailEvent: aws.String(evJSON)},
			},
		},
	}

	n, err := p.pollCloudTrailLookupEvents(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n != 1 || len(got.Records) != 1 || gotPath != "/api/v1/aws/cloudtrail/ingest" {
		t.Fatalf("expected 1 CloudTrail LookupEvents record to /api/v1/aws/cloudtrail/ingest, got n=%d len=%d path=%q", n, len(got.Records), gotPath)
	}
}
