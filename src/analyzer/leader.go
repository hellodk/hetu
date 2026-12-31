package main

import (
	"context"
	"os"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

func leaderElectionEnabled() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("LEADER_ELECTION_ENABLED")), "true")
}

// runWithLeaderElection executes fn only while holding the Kubernetes Lease
// lock when LEADER_ELECTION_ENABLED=true (SRE-08). When disabled or when no
// clientset is available, fn runs immediately (single-replica default).
func runWithLeaderElection(ctx context.Context, cs kubernetes.Interface, fn func(context.Context)) {
	if !leaderElectionEnabled() || cs == nil {
		fn(ctx)
		return
	}

	leaseNS := getEnvOrDefault("LEADER_ELECTION_NAMESPACE", getEnvOrDefault("POD_NAMESPACE", "default"))
	leaseName := getEnvOrDefault("LEADER_ELECTION_ID", "hetu-analyzer-leader")
	identity := getEnvOrDefault("POD_NAME", "")
	if identity == "" {
		if h, err := os.Hostname(); err == nil && h != "" {
			identity = h
		} else {
			identity = "hetu-analyzer"
		}
	}

	lock := &resourcelock.LeaseLock{
		LeaseMeta: metav1.ObjectMeta{
			Name:      leaseName,
			Namespace: leaseNS,
		},
		Client: cs.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{
			Identity: identity,
		},
	}

	log.Info().
		Str("lease", leaseNS+"/"+leaseName).
		Str("identity", identity).
		Msg("leader election: starting")

	leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
		Lock:            lock,
		ReleaseOnCancel: true,
		LeaseDuration:   15 * time.Second,
		RenewDeadline:   10 * time.Second,
		RetryPeriod:     2 * time.Second,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(lctx context.Context) {
				log.Info().Str("identity", identity).Msg("leader election: acquired lease")
				fn(lctx)
			},
			OnStoppedLeading: func() {
				log.Warn().Str("identity", identity).Msg("leader election: lost lease")
			},
		},
	})
}
