package main

import (
	"crypto/subtle"
	"net/http"
	"os"
	"strings"

	"github.com/rs/zerolog/log"
)

// apiAuthMiddleware enforces Bearer token authentication on /api/v1/* when
// HETU_API_TOKEN is configured. Public readiness/setup endpoints remain exempt.
func apiAuthMiddleware(next http.Handler) http.Handler {
	token := strings.TrimSpace(os.Getenv("HETU_API_TOKEN"))
	if token == "" {
		log.Warn().Msg("SECURITY: HETU_API_TOKEN is not set — /api/v1/* endpoints are unauthenticated (set HETU_API_TOKEN outside localhost/VPN)")
		return next
	}
	expected := []byte(token)
	log.Info().Msg("API Bearer token authentication enabled (HETU_API_TOKEN)")

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if r.Method == http.MethodOptions ||
			!strings.HasPrefix(p, "/api/v1/") ||
			p == "/api/v1/health" ||
			strings.HasPrefix(p, "/api/v1/setup/") {
			next.ServeHTTP(w, r)
			return
		}

		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"missing Bearer token"}}`))
			return
		}
		provided := []byte(strings.TrimPrefix(auth, "Bearer "))
		if subtle.ConstantTimeCompare(provided, expected) != 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"invalid Bearer token"}}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}
