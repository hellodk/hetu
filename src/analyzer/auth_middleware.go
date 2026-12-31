package main

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

type authContextKey string

const authUserContextKey authContextKey = "hetu.auth.user"

// authUserFromContext returns the authenticated principal name stored by
// apiAuthMiddleware, or "anonymous" when running in explicit dev mode.
func authUserFromContext(ctx context.Context) string {
	if u, ok := ctx.Value(authUserContextKey).(string); ok && u != "" {
		return u
	}
	return "anonymous"
}

func isReadOnlyPrincipal(user string) bool {
	ro := strings.TrimSpace(os.Getenv("AUTH_READONLY_USERS"))
	if ro == "" {
		return false
	}
	for _, raw := range strings.Split(ro, ",") {
		if u := strings.TrimSpace(raw); u != "" && strings.EqualFold(u, user) {
			return true
		}
	}
	return false
}

func isMutatingMethod(method string) bool {
	return method == http.MethodPost || method == http.MethodPut ||
		method == http.MethodPatch || method == http.MethodDelete
}

// authRoleFromPrincipal maps an authenticated principal to its effective role.
// Precedence: admin (AUTH_ADMIN_USERS) > readonly (AUTH_READONLY_USERS) > operator.
func authRoleFromPrincipal(user string) string {
	admins := strings.TrimSpace(os.Getenv("AUTH_ADMIN_USERS"))
	if admins != "" {
		for _, raw := range strings.Split(admins, ",") {
			if u := strings.TrimSpace(raw); u != "" && strings.EqualFold(u, user) {
				return "admin"
			}
		}
	}
	if isReadOnlyPrincipal(user) {
		return "readonly"
	}
	return "operator"
}

func isAdminConfigReadPath(path string) bool {
	return path == "/api/v1/config" ||
		path == "/api/v1/llm/config" ||
		strings.HasPrefix(path, "/api/v1/config/")
}

func enforceReadOnlyRBAC(next http.Handler, w http.ResponseWriter, r *http.Request, user string) {
	role := authRoleFromPrincipal(user)
	if isMutatingMethod(r.Method) && role == "readonly" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"read-only principal cannot perform mutating requests"}}`))
		return
	}
	if r.Method == http.MethodGet && role == "readonly" && isAdminConfigReadPath(r.URL.Path) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"read-only principal cannot access admin configuration endpoints"}}`))
		return
	}
	if ns := strings.TrimSpace(r.URL.Query().Get("namespace")); ns != "" && role != "admin" {
		if !isNamespaceAuthorized(user, ns) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":"forbidden_namespace","message":"principal is not authorized for requested namespace"}}`))
			return
		}
	}
	ctx := context.WithValue(r.Context(), authUserContextKey, user)
	next.ServeHTTP(w, r.WithContext(ctx))
}

func audContains(raw json.RawMessage, expected string) bool {
	if len(raw) == 0 {
		return false
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return single == expected
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err == nil {
		for _, a := range many {
			if a == expected {
				return true
			}
		}
	}
	return false
}

type oidcVerifier struct {
	issuer   string
	audience string
	mu       sync.RWMutex
	keys     map[string]*rsa.PublicKey
	fetched  time.Time
	client   *http.Client
}

func newOIDCVerifier(issuer, audience string) *oidcVerifier {
	return &oidcVerifier{
		issuer:   strings.TrimRight(issuer, "/"),
		audience: strings.TrimSpace(audience),
		keys:     make(map[string]*rsa.PublicKey),
		client:   &http.Client{Timeout: 8 * time.Second},
	}
}

func (v *oidcVerifier) refreshJWKS() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if time.Since(v.fetched) < 10*time.Minute && len(v.keys) > 0 {
		return nil
	}
	discURL := v.issuer + "/.well-known/openid-configuration"
	resp, err := v.client.Get(discURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var disc struct {
		JWKSURI string `json:"jwks_uri"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&disc); err != nil || disc.JWKSURI == "" {
		return fmt.Errorf("invalid OIDC discovery response from %s", discURL)
	}
	jresp, err := v.client.Get(disc.JWKSURI)
	if err != nil {
		return err
	}
	defer jresp.Body.Close()
	var jwks struct {
		Keys []struct {
			Kid string `json:"kid"`
			Kty string `json:"kty"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(jresp.Body).Decode(&jwks); err != nil {
		return err
	}
	next := make(map[string]*rsa.PublicKey, len(jwks.Keys))
	for _, k := range jwks.Keys {
		if k.Kty != "RSA" || k.N == "" || k.E == "" {
			continue
		}
		nb, err1 := base64.RawURLEncoding.DecodeString(k.N)
		eb, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil {
			continue
		}
		eInt := 0
		for _, b := range eb {
			eInt = eInt<<8 | int(b)
		}
		next[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: eInt}
	}
	v.keys = next
	v.fetched = time.Now()
	return nil
}

func (v *oidcVerifier) verifyRS256(token string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", fmt.Errorf("malformed JWT")
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", err
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil || hdr.Alg != "RS256" {
		return "", fmt.Errorf("unsupported JWT alg %q", hdr.Alg)
	}
	if err := v.refreshJWKS(); err != nil {
		return "", err
	}
	v.mu.RLock()
	pub := v.keys[hdr.Kid]
	v.mu.RUnlock()
	if pub == nil {
		return "", fmt.Errorf("unknown JWKS kid %q", hdr.Kid)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig); err != nil {
		return "", fmt.Errorf("invalid JWT signature")
	}
	payBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", err
	}
	var claims struct {
		Iss               string          `json:"iss"`
		Aud               json.RawMessage `json:"aud"`
		Exp               int64           `json:"exp"`
		Nbf               int64           `json:"nbf"`
		Sub               string          `json:"sub"`
		PreferredUsername string          `json:"preferred_username"`
	}
	if err := json.Unmarshal(payBytes, &claims); err != nil {
		return "", err
	}
	now := time.Now().Unix()
	if claims.Exp <= 0 {
		return "", fmt.Errorf("JWT missing exp claim")
	}
	if now > claims.Exp {
		return "", fmt.Errorf("JWT expired")
	}
	if claims.Nbf > 0 && now < claims.Nbf {
		return "", fmt.Errorf("JWT not yet valid")
	}
	if claims.Iss == "" {
		return "", fmt.Errorf("JWT missing iss claim")
	}
	if strings.TrimRight(claims.Iss, "/") != v.issuer {
		return "", fmt.Errorf("JWT issuer mismatch")
	}
	if v.audience != "" && !audContains(claims.Aud, v.audience) {
		return "", fmt.Errorf("JWT audience mismatch")
	}
	if claims.PreferredUsername != "" {
		return claims.PreferredUsername, nil
	}
	return claims.Sub, nil
}

// apiAuthMiddleware enforces Bearer authentication via HETU_API_TOKEN and/or
// Keycloak OIDC JWT verification (OIDC_ISSUER_URL, e.g. http://keycloak.local:5080/realms/hetu).
// Fails closed unless HETU_AUTH_DISABLED=true or HETU_DEV_MODE=true is set explicitly.
func apiAuthMiddleware(next http.Handler) http.Handler {
	token := strings.TrimSpace(os.Getenv("HETU_API_TOKEN"))
	issuer := strings.TrimSpace(os.Getenv("OIDC_ISSUER_URL"))
	audience := strings.TrimSpace(os.Getenv("OIDC_AUDIENCE"))
	devBypass := strings.EqualFold(strings.TrimSpace(os.Getenv("HETU_AUTH_DISABLED")), "true") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("HETU_DEV_MODE")), "true")

	if token == "" && issuer == "" {
		if devBypass {
			log.Warn().Msg("SECURITY: HETU_AUTH_DISABLED/HETU_DEV_MODE enabled — /api/v1/* endpoints are unauthenticated (local dev only)")
			return next
		}
		log.Error().Msg("SECURITY: neither HETU_API_TOKEN nor OIDC_ISSUER_URL is set — failing closed for /api/v1/* (set HETU_AUTH_DISABLED=true only for local dev)")
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p := r.URL.Path
			if r.Method == http.MethodOptions ||
				!strings.HasPrefix(p, "/api/v1/") ||
				strings.HasPrefix(p, "/api/v1/setup/") {
				next.ServeHTTP(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"auth_not_configured","message":"authentication is not configured; set HETU_API_TOKEN or OIDC_ISSUER_URL (or HETU_AUTH_DISABLED=true for local dev)"}}`))
		})
	}

	var oidc *oidcVerifier
	if issuer != "" {
		if audience == "" {
			if strings.EqualFold(strings.TrimSpace(os.Getenv("OIDC_REQUIRE_AUDIENCE")), "true") {
				log.Error().Str("issuer", issuer).Msg("SECURITY: OIDC_REQUIRE_AUDIENCE=true but OIDC_AUDIENCE is empty — rejecting OIDC tokens")
			} else {
				log.Warn().Str("issuer", issuer).Msg("SECURITY: OIDC_ISSUER_URL is set without OIDC_AUDIENCE — audience claim validation is disabled")
			}
		}
		oidc = newOIDCVerifier(issuer, audience)
		log.Info().Str("issuer", issuer).Str("audience", audience).Msg("Keycloak / OIDC JWT authentication enabled")
	}
	requireAud := strings.EqualFold(strings.TrimSpace(os.Getenv("OIDC_REQUIRE_AUDIENCE")), "true")
	if token != "" {
		log.Info().Msg("API Bearer token authentication enabled (HETU_API_TOKEN)")
	}
	expected := []byte(token)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if r.Method == http.MethodOptions ||
			!strings.HasPrefix(p, "/api/v1/") ||
			strings.HasPrefix(p, "/api/v1/setup/") {
			next.ServeHTTP(w, r)
			return
		}

		raw := ""
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
			raw = strings.TrimPrefix(auth, "Bearer ")
		} else if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			// Browsers cannot attach custom Authorization headers on WebSocket
			// upgrades; allow token only on WS handshake via Sec-WebSocket-Protocol
			// ("bearer, <token>") or ?token=<token>.
			if proto := r.Header.Get("Sec-WebSocket-Protocol"); proto != "" {
				parts := strings.Split(proto, ",")
				if len(parts) == 2 && strings.EqualFold(strings.TrimSpace(parts[0]), "bearer") {
					raw = strings.TrimSpace(parts[1])
				}
			}
			if raw == "" {
				raw = strings.TrimSpace(r.URL.Query().Get("token"))
			}
		}
		if raw == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"missing Bearer token"}}`))
			return
		}

		if token != "" && subtle.ConstantTimeCompare([]byte(raw), expected) == 1 {
			enforceReadOnlyRBAC(next, w, r, "api-token")
			return
		}
		if oidc != nil && !(requireAud && audience == "") {
			if user, err := oidc.verifyRS256(raw); err == nil {
				enforceReadOnlyRBAC(next, w, r, user)
				return
			}
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"invalid Bearer token"}}`))
	})
}
