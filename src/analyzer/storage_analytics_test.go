package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestErrorAggregator_IngestHookSkipsDuplicates(t *testing.T) {
	ea := NewErrorAggregator()
	var got []string
	ea.AttachIngestHook(func(evt IngestEvent) {
		got = append(got, evt.SourceID)
	})

	evt := IngestEvent{
		Timestamp:   time.Now().UTC(),
		Namespace:   "default",
		Pod:         "api-1",
		Service:     "api",
		Level:       "error",
		Reason:      "OOMKilled",
		Fingerprint: "fp-1",
		Message:     "container killed",
		SourceID:    "evt-uid-1",
	}
	ea.Ingest(evt)
	ea.Ingest(evt) // duplicate SourceID should not fire hook

	if len(got) != 1 || got[0] != "evt-uid-1" {
		t.Fatalf("expected hook to fire once for evt-uid-1, got %v", got)
	}
}

func TestClickHouseAnalytics_StartErrorIngestSink(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	done := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		select {
		case done <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ch := &ClickHouseAnalytics{
		endpoint: srv.URL,
		database: "hetu",
		client:   srv.Client(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	enqueue := ch.StartErrorIngestSink(ctx, "test-cluster", 8)
	enqueue(IngestEvent{
		Timestamp:   time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC),
		Namespace:   "prod",
		Pod:         "web-0",
		Service:     "web",
		Level:       "error",
		Reason:      "CrashLoopBackOff",
		Fingerprint: "fp-sink-1",
		Message:     "exit code 1",
	})

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for async ClickHouse insert")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 || !strings.Contains(bodies[0], `"fp-sink-1"`) {
		t.Fatalf("unexpected ClickHouse insert bodies: %v", bodies)
	}
}
