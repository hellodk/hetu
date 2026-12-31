package main

import (
	"net/http"
	"os"
	"strings"
)

// handleSystemCapabilities returns the live, runtime-verified state of
// optional subsystems so operators and the UI never assume a documented
// feature is active when it is unconfigured (UX-02, UX-03).
func (a *Analyzer) handleSystemCapabilities(w http.ResponseWriter, r *http.Request) {
	authMode := "unconfigured"
	switch {
	case strings.TrimSpace(os.Getenv("OIDC_ISSUER_URL")) != "":
		authMode = "oidc"
	case strings.TrimSpace(os.Getenv("HETU_API_TOKEN")) != "":
		authMode = "bearer-token"
	case strings.EqualFold(strings.TrimSpace(os.Getenv("HETU_AUTH_DISABLED")), "true") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("HETU_DEV_MODE")), "true"):
		authMode = "dev-bypass"
	}

	writeJSON(w, map[string]any{
		"version": version,
		"auth": map[string]any{
			"mode":       authMode,
			"rbacScoped": strings.TrimSpace(os.Getenv("AUTH_ADMIN_USERS")) != "" || strings.TrimSpace(os.Getenv("AUTH_ALLOWED_NAMESPACES")) != "",
			"devBypass":  authMode == "dev-bypass",
		},
		"persistence": map[string]any{
			"postgresConnected":   a.pgPersister != nil,
			"postgresRequired":    os.Getenv("POSTGRES_REQUIRED") == "true",
			"clickhouseConnected": a.chAnalytics != nil,
		},
		"ha": map[string]any{
			"leaderElectionEnabled": leaderElectionEnabled(),
		},
		"integrations": map[string]any{
			"trivyEndpoint": "/api/v1/security/vulnerabilities",
			"multiCluster":  a.multiCluster != nil,
			"clickhouse":    a.chAnalytics != nil,
			"vpcFlowLogs":   a.awsNetwork != nil,
			"cloudTrail":    a.awsNetwork != nil,
		},
	})
}
