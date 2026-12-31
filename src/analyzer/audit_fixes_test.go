package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	types "github.com/hellodk/hetu/pkg/types"
)

func signTestJWT(t *testing.T, priv *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	hdrJSON, err := json.Marshal(map[string]any{"alg": "RS256", "kid": kid, "typ": "JWT"})
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	payJSON, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	hdr := base64.RawURLEncoding.EncodeToString(hdrJSON)
	pay := base64.RawURLEncoding.EncodeToString(payJSON)
	signingInput := hdr + "." + pay
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestAPIAuthMiddleware_FailsClosedWhenUnconfigured(t *testing.T) {
	t.Setenv("HETU_API_TOKEN", "")
	t.Setenv("OIDC_ISSUER_URL", "")
	t.Setenv("HETU_AUTH_DISABLED", "")
	t.Setenv("HETU_DEV_MODE", "")

	h := apiAuthMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when auth unconfigured, got %d", rec.Code)
	}

	// Liveness probe stays public.
	healthzReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	healthzRec := httptest.NewRecorder()
	h.ServeHTTP(healthzRec, healthzReq)
	if healthzRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /healthz, got %d", healthzRec.Code)
	}
}

func TestAPIAuthMiddleware_ProtectsHealthAndAllowsDevBypass(t *testing.T) {
	t.Setenv("HETU_API_TOKEN", "secret-token")
	t.Setenv("OIDC_ISSUER_URL", "")
	t.Setenv("HETU_AUTH_DISABLED", "")

	var seenUser string
	h := apiAuthMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenUser = authUserFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on /api/v1/health without token, got %d", rec.Code)
	}

	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	req2.Header.Set("Authorization", "Bearer secret-token")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid Bearer token, got %d", rec2.Code)
	}
	if seenUser != "api-token" {
		t.Fatalf("expected principal api-token, got %q", seenUser)
	}
}

func TestOIDCVerifier_StrictClaimsValidation(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	const issuer = "https://idp.example.com/realms/hetu"
	v := newOIDCVerifier(issuer, "hetu-api")
	v.keys = map[string]*rsa.PublicKey{"k1": &priv.PublicKey}
	v.fetched = time.Now()

	future := time.Now().Add(10 * time.Minute).Unix()
	past := time.Now().Add(-10 * time.Minute).Unix()

	cases := []struct {
		name    string
		claims  map[string]any
		wantErr bool
		wantSub string
	}{
		{
			name:    "valid string audience",
			claims:  map[string]any{"iss": issuer, "aud": "hetu-api", "exp": future, "preferred_username": "alice"},
			wantSub: "alice",
		},
		{
			name:    "valid array audience",
			claims:  map[string]any{"iss": issuer, "aud": []string{"other", "hetu-api"}, "exp": future, "sub": "bob"},
			wantSub: "bob",
		},
		{
			name:    "missing exp rejected",
			claims:  map[string]any{"iss": issuer, "aud": "hetu-api", "sub": "bob"},
			wantErr: true,
		},
		{
			name:    "expired rejected",
			claims:  map[string]any{"iss": issuer, "aud": "hetu-api", "exp": past, "sub": "bob"},
			wantErr: true,
		},
		{
			name:    "missing iss rejected",
			claims:  map[string]any{"aud": "hetu-api", "exp": future, "sub": "bob"},
			wantErr: true,
		},
		{
			name:    "wrong audience rejected",
			claims:  map[string]any{"iss": issuer, "aud": "other-app", "exp": future, "sub": "bob"},
			wantErr: true,
		},
		{
			name:    "future nbf rejected",
			claims:  map[string]any{"iss": issuer, "aud": "hetu-api", "exp": future, "nbf": future, "sub": "bob"},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tok := signTestJWT(t, priv, "k1", tc.claims)
			user, err := v.verifyRS256(tok)
			if tc.wantErr && err == nil {
				t.Fatalf("expected error, got nil (user=%q)", user)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tc.wantErr && user != tc.wantSub {
				t.Fatalf("expected user %q, got %q", tc.wantSub, user)
			}
		})
	}
}

func TestCheckWSOrigin(t *testing.T) {
	t.Setenv("ALLOWED_ORIGINS", "https://hetu.example.com")
	t.Setenv("CORS_ORIGINS", "")

	reqSame := httptest.NewRequest(http.MethodGet, "/api/v1/k8s/pods/default/app/logs", nil)
	reqSame.Host = "analyzer.local:8081"
	reqSame.Header.Set("Origin", "http://analyzer.local:8081")
	if !checkWSOrigin(reqSame) {
		t.Fatal("expected same-host origin to be allowed")
	}

	reqAllowed := httptest.NewRequest(http.MethodGet, "/api/v1/k8s/pods/default/app/logs", nil)
	reqAllowed.Host = "analyzer.local:8081"
	reqAllowed.Header.Set("Origin", "https://hetu.example.com")
	if !checkWSOrigin(reqAllowed) {
		t.Fatal("expected configured ALLOWED_ORIGINS origin to be allowed")
	}

	reqEvil := httptest.NewRequest(http.MethodGet, "/api/v1/k8s/pods/default/app/logs", nil)
	reqEvil.Host = "analyzer.local:8081"
	reqEvil.Header.Set("Origin", "https://evil.example.org")
	if checkWSOrigin(reqEvil) {
		t.Fatal("expected untrusted origin to be rejected")
	}
}

func TestErrorAggregator_DeduplicatesSourceID(t *testing.T) {
	ea := NewErrorAggregator()
	evt := IngestEvent{
		Timestamp:   time.Now(),
		Namespace:   "default",
		Pod:         "api-0",
		Service:     "api-0",
		Level:       "warn",
		Message:     "Back-off restarting failed container",
		Reason:      "BackOff",
		Fingerprint: "BackOff/default/api-0",
		SourceID:    "uid-123|2026-12-31T00:00:00Z",
	}

	ea.Ingest(evt)
	ea.Ingest(evt)
	ea.Ingest(evt)

	grp := ea.groups[evt.Fingerprint]
	if grp == nil {
		t.Fatal("expected error group to be created")
	}
	if grp.Count != 1 {
		t.Fatalf("expected deduplicated count 1, got %d", grp.Count)
	}
}

func TestPublishPreliminaryReport_DoesNotPoisonHistory(t *testing.T) {
	a := &Analyzer{
		subscribers: make(map[chan *types.ClusterHealthReport]struct{}),
	}
	completed := &types.ClusterHealthReport{
		Scores: &types.HealthScores{Overall: 80},
	}
	prelim := &types.ClusterHealthReport{
		Scores: &types.HealthScores{Overall: 50},
	}

	// Cold start: preliminary populates latestReport so UI sees data, but not history.
	a.publishPreliminaryReport(prelim)
	if a.latestReport != prelim {
		t.Fatal("expected cold-start preliminary report to set latestReport")
	}
	if len(a.reportHistory) != 0 {
		t.Fatalf("expected reportHistory length 0, got %d", len(a.reportHistory))
	}

	// After a completed report exists, preliminary must not overwrite it.
	a.publishReport(completed)
	a.publishPreliminaryReport(prelim)
	if a.latestReport != completed {
		t.Fatal("expected preliminary report not to overwrite completed latestReport")
	}
	if len(a.reportHistory) != 1 {
		t.Fatalf("expected reportHistory length 1, got %d", len(a.reportHistory))
	}
}

func TestAnalyzer_DailyTokenBudget(t *testing.T) {
	a := &Analyzer{
		config: Config{DailyTokenBudget: 100},
	}
	if err := a.checkDailyTokenBudget(); err != nil {
		t.Fatalf("expected budget check to pass initially, got: %v", err)
	}
	a.recordDailyTokens(100)
	if err := a.checkDailyTokenBudget(); err == nil {
		t.Fatal("expected budget check to fail once daily limit is reached")
	}
}

func TestIsNamespaceAuthorized(t *testing.T) {
	t.Setenv("AUTH_ADMIN_USERS", "")
	t.Setenv("AUTH_ALLOWED_NAMESPACES", "")
	if !isNamespaceAuthorized("anyone", "default") {
		t.Fatal("expected allow-all when RBAC env vars are unset")
	}

	t.Setenv("AUTH_ADMIN_USERS", "alice")
	t.Setenv("AUTH_ALLOWED_NAMESPACES", "dev,staging")
	if !isNamespaceAuthorized("alice", "production") {
		t.Fatal("expected admin alice to be authorized in production")
	}
	if !isNamespaceAuthorized("bob", "staging") {
		t.Fatal("expected bob to be authorized in staging")
	}
	if isNamespaceAuthorized("bob", "production") {
		t.Fatal("expected bob to be denied in production")
	}
}

func TestAPIAuthMiddleware_ReadOnlyRBAC(t *testing.T) {
	t.Setenv("HETU_API_TOKEN", "secret-token")
	t.Setenv("OIDC_ISSUER_URL", "")
	t.Setenv("AUTH_READONLY_USERS", "api-token")

	h := apiAuthMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	getReq.Header.Set("Authorization", "Bearer secret-token")
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("expected GET 200 for read-only principal, got %d", getRec.Code)
	}

	postReq := httptest.NewRequest(http.MethodPost, "/api/v1/analyze", nil)
	postReq.Header.Set("Authorization", "Bearer secret-token")
	postRec := httptest.NewRecorder()
	h.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusForbidden {
		t.Fatalf("expected POST 403 for read-only principal, got %d", postRec.Code)
	}
}

func TestAPIAuthMiddleware_ReadNamespaceAndConfigScoping(t *testing.T) {
	t.Setenv("HETU_API_TOKEN", "secret-token")
	t.Setenv("OIDC_ISSUER_URL", "")
	t.Setenv("AUTH_ADMIN_USERS", "admin-user")
	t.Setenv("AUTH_READONLY_USERS", "api-token")
	t.Setenv("AUTH_ALLOWED_NAMESPACES", "dev,staging")

	if got := authRoleFromPrincipal("admin-user"); got != "admin" {
		t.Fatalf("expected admin role, got %q", got)
	}
	if got := authRoleFromPrincipal("api-token"); got != "readonly" {
		t.Fatalf("expected readonly role, got %q", got)
	}
	if got := authRoleFromPrincipal("dev-user"); got != "operator" {
		t.Fatalf("expected operator role, got %q", got)
	}

	h := apiAuthMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Read-only principal denied on admin config read endpoint.
	cfgReq := httptest.NewRequest(http.MethodGet, "/api/v1/config", nil)
	cfgReq.Header.Set("Authorization", "Bearer secret-token")
	cfgRec := httptest.NewRecorder()
	h.ServeHTTP(cfgRec, cfgReq)
	if cfgRec.Code != http.StatusForbidden {
		t.Fatalf("expected GET /api/v1/config 403 for read-only principal, got %d", cfgRec.Code)
	}

	// Non-admin denied on unauthorized namespace query param.
	denyNsReq := httptest.NewRequest(http.MethodGet, "/api/v1/errors/groups?namespace=production", nil)
	denyNsReq.Header.Set("Authorization", "Bearer secret-token")
	denyNsRec := httptest.NewRecorder()
	h.ServeHTTP(denyNsRec, denyNsReq)
	if denyNsRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed namespace query param, got %d", denyNsRec.Code)
	}

	// Non-admin allowed on permitted namespace query param.
	okNsReq := httptest.NewRequest(http.MethodGet, "/api/v1/errors/groups?namespace=staging", nil)
	okNsReq.Header.Set("Authorization", "Bearer secret-token")
	okNsRec := httptest.NewRecorder()
	h.ServeHTTP(okNsRec, okNsReq)
	if okNsRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for allowed namespace query param, got %d", okNsRec.Code)
	}
}

func TestAPIAuthMiddleware_WebSocketTokenAuth(t *testing.T) {
	t.Setenv("HETU_API_TOKEN", "ws-secret")
	t.Setenv("OIDC_ISSUER_URL", "")
	t.Setenv("AUTH_ALLOWED_NAMESPACES", "")
	t.Setenv("AUTH_READONLY_USERS", "")

	h := apiAuthMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Regular HTTP GET with ?token= must still be rejected.
	httpReq := httptest.NewRequest(http.MethodGet, "/api/v1/health?token=ws-secret", nil)
	httpRec := httptest.NewRecorder()
	h.ServeHTTP(httpRec, httpReq)
	if httpRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for query token on non-WS request, got %d", httpRec.Code)
	}

	// WebSocket upgrade with ?token= is accepted.
	wsQueryReq := httptest.NewRequest(http.MethodGet, "/api/v1/k8s/pods/default/nginx/logs?token=ws-secret", nil)
	wsQueryReq.Header.Set("Upgrade", "websocket")
	wsQueryRec := httptest.NewRecorder()
	h.ServeHTTP(wsQueryRec, wsQueryReq)
	if wsQueryRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for WS query token, got %d", wsQueryRec.Code)
	}

	// WebSocket upgrade with Sec-WebSocket-Protocol: bearer,<tok> is accepted.
	wsProtoReq := httptest.NewRequest(http.MethodGet, "/api/v1/k8s/pods/default/nginx/logs", nil)
	wsProtoReq.Header.Set("Upgrade", "websocket")
	wsProtoReq.Header.Set("Sec-WebSocket-Protocol", "bearer, ws-secret")
	wsProtoRec := httptest.NewRecorder()
	h.ServeHTTP(wsProtoRec, wsProtoReq)
	if wsProtoRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for WS subprotocol bearer token, got %d", wsProtoRec.Code)
	}
}

func TestHandlePodLogsWS_NamespaceRBAC(t *testing.T) {
	t.Setenv("AUTH_ADMIN_USERS", "admin-user")
	t.Setenv("AUTH_ALLOWED_NAMESPACES", "dev")

	wh := &WorkloadHandler{}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/k8s/pods/prod/api-0/logs", nil)
	req.SetPathValue("namespace", "prod")
	req.SetPathValue("name", "api-0")
	req = req.WithContext(context.WithValue(req.Context(), authUserContextKey, "dev-user"))
	rec := httptest.NewRecorder()

	wh.handlePodLogsWS(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed pod log namespace, got %d", rec.Code)
	}
}

func TestAttachCollectorAuth(t *testing.T) {
	t.Setenv("HETU_API_TOKEN", "fallback-tok")
	t.Setenv("COLLECTOR_API_TOKEN", "collector-tok")

	req := httptest.NewRequest(http.MethodGet, "http://collector:8080/api/v1/events", nil)
	attachCollectorAuth(req)
	if got := req.Header.Get("Authorization"); got != "Bearer collector-tok" {
		t.Fatalf("expected COLLECTOR_API_TOKEN to take precedence, got %q", got)
	}

	t.Setenv("COLLECTOR_API_TOKEN", "")
	req2 := httptest.NewRequest(http.MethodGet, "http://collector:8080/api/v1/events", nil)
	attachCollectorAuth(req2)
	if got := req2.Header.Get("Authorization"); got != "Bearer fallback-tok" {
		t.Fatalf("expected fallback to HETU_API_TOKEN, got %q", got)
	}
}

func TestErrorAggregator_UsesEventTimestamp(t *testing.T) {
	ea := NewErrorAggregator()
	srcTS := time.Date(2025, 6, 1, 10, 15, 30, 0, time.UTC)
	ea.Ingest(IngestEvent{
		Timestamp:   srcTS,
		Namespace:   "default",
		Pod:         "api-0",
		Service:     "api",
		Level:       "error",
		Reason:      "OOMKilled",
		Fingerprint: "fp-ts-test",
		Message:     "killed",
	})

	ea.mu.RLock()
	grp := ea.groups["fp-ts-test"]
	occs := ea.occurrences["fp-ts-test"]
	ea.mu.RUnlock()

	if grp == nil || !grp.FirstSeen.Equal(srcTS) || !grp.LastSeen.Equal(srcTS) {
		t.Fatalf("expected group FirstSeen/LastSeen=%v, got %+v", srcTS, grp)
	}
	if len(occs) != 1 || !occs[0].Timestamp.Equal(srcTS) {
		t.Fatalf("expected occurrence timestamp=%v, got %+v", srcTS, occs)
	}
}
