package main

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestParseTrivyReport(t *testing.T) {
	item := unstructured.Unstructured{
		Object: map[string]any{
			"metadata": map[string]any{
				"namespace": "prod",
				"name":      "replicaset-api-abc-app",
			},
			"report": map[string]any{
				"artifact": map[string]any{
					"repository": "ghcr.io/example/api",
					"tag":        "v1.2.3",
				},
				"scanner": map[string]any{
					"name": "Trivy",
				},
				"updateTimestamp": "2026-12-31T00:00:00Z",
				"summary": map[string]any{
					"criticalCount": int64(2),
					"highCount":     int64(5),
					"mediumCount":   float64(9),
					"lowCount":      int64(3),
					"unknownCount":  int64(1),
				},
			},
		},
	}

	got := parseTrivyReport(item)
	if got.Image != "ghcr.io/example/api:v1.2.3" {
		t.Fatalf("unexpected image: %q", got.Image)
	}
	if got.Scanner != "Trivy" {
		t.Fatalf("unexpected scanner: %q", got.Scanner)
	}
	if got.Summary.Critical != 2 || got.Summary.High != 5 || got.Summary.Medium != 9 || got.Summary.Low != 3 || got.Summary.Unknown != 1 {
		t.Fatalf("unexpected summary: %+v", got.Summary)
	}
}

func TestScanTrivyVulnerabilities_NilClient(t *testing.T) {
	resp := scanTrivyVulnerabilities(context.Background(), nil, "")
	if resp.Installed {
		t.Fatal("expected Installed=false with nil dynamic client")
	}
	if resp.Message == "" {
		t.Fatal("expected explanatory message when client unavailable")
	}
}

func TestRunWithLeaderElection_DisabledRunsImmediately(t *testing.T) {
	t.Setenv("LEADER_ELECTION_ENABLED", "")
	called := false
	runWithLeaderElection(context.Background(), nil, func(ctx context.Context) {
		called = true
	})
	if !called {
		t.Fatal("expected callback to run immediately when leader election disabled")
	}
}
