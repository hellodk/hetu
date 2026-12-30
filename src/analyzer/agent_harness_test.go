package main

import (
	"context"
	"strings"
	"testing"
)

func TestAgentHarness_EnforcesMaxHopsCycleGuardAndReadOnlyTier(t *testing.T) {
	h := NewAgentHarness()
	h.maxHops = 2
	calls := 0

	h.Register(ToolSpec{
		Name:     "ro_tool",
		Category: "test",
		Tier:     agentTierReadOnly,
	}, func(_ context.Context, args map[string]any) (string, string, error) {
		calls++
		return "ref-1", "evidence ok", nil
	})
	h.Register(ToolSpec{
		Name:     "delete_pod",
		Category: "test",
		Tier:     agentTierMutatingBlocked,
	}, func(_ context.Context, _ map[string]any) (string, string, error) {
		t.Fatal("mutating tool must never execute in RCA harness")
		return "", "", nil
	})

	res := h.RunLoop(context.Background(), func(_ context.Context, hop int, _ *EvidenceBlackboard) ([]ToolCallRequest, error) {
		if hop == 1 {
			return []ToolCallRequest{
				{Name: "ro_tool", Args: map[string]any{"ns": "default"}},
				{Name: "delete_pod"},
				{Name: "unknown_tool"},
			}, nil
		}
		// Repeat exact same call -> cycle guard must skip it
		return []ToolCallRequest{
			{Name: "ro_tool", Args: map[string]any{"ns": "default"}},
		}, nil
	})

	if calls != 1 {
		t.Fatalf("expected ro_tool called once, got %d", calls)
	}
	if res.SkippedCalls != 3 {
		t.Fatalf("expected 3 skipped calls (mutating + unknown + duplicate), got %d", res.SkippedCalls)
	}
	if res.StopReason != "cycle_guard" {
		t.Fatalf("expected stop reason cycle_guard, got %s", res.StopReason)
	}
	if len(res.Evidence) != 1 || res.Evidence[0].ID != "EV-1" {
		t.Fatalf("expected EV-1 on blackboard, got %+v", res.Evidence)
	}
}

func TestScrubSearchQuery_RemovesSensitiveIdentifiers(t *testing.T) {
	in := "pod my-api-7f8a9b12-x4k2p at 10.244.195.175 account 123456789012 arn:aws:s3:::my-bucket user@example.com Bearer eyJhbGciOiJIUzI1NiJ9 ImagePullBackOff"
	out := ScrubSearchQuery(in)

	for _, forbidden := range []string{"10.244.195.175", "123456789012", "arn:aws:s3", "user@example.com", "eyJhbGciOiJIUzI1NiJ9", "7f8a9b12-x4k2p"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("expected %q to be scrubbed from %q", forbidden, out)
		}
	}
	if !strings.Contains(out, "ImagePullBackOff") {
		t.Fatalf("expected error keyword ImagePullBackOff preserved, got %q", out)
	}
}

func TestRCAEngine_CollectHarnessEvidence(t *testing.T) {
	h := NewAgentHarness()
	h.Register(ToolSpec{
		Name:     "get_service_accounts",
		Category: "security_rbac",
		Tier:     agentTierReadOnly,
	}, func(_ context.Context, args map[string]any) (string, string, error) {
		ns, _ := args["namespace"].(string)
		return "serviceaccounts:" + ns, `[{"name":"api-sa","roleArn":"arn:aws:iam::111122223333:role/api"}]`, nil
	})

	engine := &RCAEngine{}
	engine.SetAgentHarness(h)
	inc := &Incident{
		ID: 42,
		Signals: []Signal{
			{Namespace: "prod", Service: "api", Kind: "PodCrash"},
		},
	}

	ev := engine.collectHarnessEvidence(context.Background(), inc)
	if !strings.Contains(ev, "[EV-1]") || !strings.Contains(ev, "serviceaccounts:prod") || !strings.Contains(ev, "api-sa") {
		t.Fatalf("expected grounded SA evidence in blackboard output, got:\n%s", ev)
	}
}
