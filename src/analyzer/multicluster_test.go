package main

import (
	"net/http"
	"testing"
	"time"
)

func TestMultiClusterRegistry_RegisterHeartbeatAndSummary(t *testing.T) {
	reg := NewMultiClusterRegistry(10)

	c1, err := reg.Register(ClusterRegistration{ID: "prod-us-1", Tenant: "acme", Region: "us-east-1", Environment: "prod"})
	if err != nil {
		t.Fatalf("register c1: %v", err)
	}
	if c1.Status != "pending" {
		t.Fatalf("expected pending before heartbeat, got %q", c1.Status)
	}

	if _, err := reg.Register(ClusterRegistration{ID: "bad id!", Tenant: "acme"}); err == nil {
		t.Fatal("expected invalid cluster id to fail")
	}

	hb, status, err := reg.Heartbeat("prod-us-1", "acme", ClusterTelemetrySummary{
		TotalNodes: 10, TotalPods: 120, HealthyPods: 118, OpenIncidents: 2, HealthScore: 88,
	})
	if err != nil || status != http.StatusOK || hb.Status != "online" {
		t.Fatalf("heartbeat failed: status=%d err=%v hb=%+v", status, err, hb)
	}

	sum := reg.Summary("acme")
	if sum["totalClusters"] != 1 || sum["online"] != 1 || sum["totalNodes"] != 10 || sum["avgHealth"] != 88 {
		t.Fatalf("unexpected summary: %+v", sum)
	}
}

func TestMultiClusterRegistry_TenantIsolationAndStale(t *testing.T) {
	reg := NewMultiClusterRegistry(2)
	if _, err := reg.Register(ClusterRegistration{ID: "c-a", Tenant: "tenant-a"}); err != nil {
		t.Fatalf("register c-a: %v", err)
	}
	if _, err := reg.Register(ClusterRegistration{ID: "c-b", Tenant: "tenant-b"}); err != nil {
		t.Fatalf("register c-b: %v", err)
	}
	if _, err := reg.Register(ClusterRegistration{ID: "c-c", Tenant: "tenant-c"}); err == nil {
		t.Fatal("expected registry capacity limit to reject third cluster")
	}

	// tenant-a cannot read, heartbeat, or delete tenant-b's cluster
	if _, status, err := reg.Get("c-b", "tenant-a"); err == nil || status != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-tenant get, got status=%d err=%v", status, err)
	}
	if _, status, err := reg.Heartbeat("c-b", "tenant-a", ClusterTelemetrySummary{}); err == nil || status != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-tenant heartbeat, got status=%d err=%v", status, err)
	}
	if status, err := reg.Delete("c-b", "tenant-a"); err == nil || status != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-tenant delete, got status=%d err=%v", status, err)
	}

	// List scoped to tenant-a returns only c-a
	listA := reg.List("tenant-a")
	if len(listA) != 1 || listA[0].ID != "c-a" {
		t.Fatalf("expected only c-a for tenant-a, got %+v", listA)
	}

	// Stale detection
	reg.mu.Lock()
	reg.clusters["c-a"].LastHeartbeat = time.Now().UTC().Add(-10 * time.Minute)
	reg.mu.Unlock()
	got, _, err := reg.Get("c-a", "tenant-a")
	if err != nil || got.Status != "stale" {
		t.Fatalf("expected stale status, got status=%v err=%v", got, err)
	}
}
