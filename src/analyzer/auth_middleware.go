package main

import (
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
		Iss               string `json:"iss"`
		Exp               int64  `json:"exp"`
		Sub               string `json:"sub"`
		PreferredUsername string `json:"preferred_username"`
	}
	if err := json.Unmarshal(payBytes, &claims); err != nil {
		return "", err
	}
	if claims.Exp > 0 && time.Now().Unix() > claims.Exp {
		return "", fmt.Errorf("JWT expired")
	}
	if claims.Iss != "" && strings.TrimRight(claims.Iss, "/") != v.issuer {
		return "", fmt.Errorf("JWT issuer mismatch")
	}
	if claims.PreferredUsername != "" {
		return claims.PreferredUsername, nil
	}
	return claims.Sub, nil
}

// apiAuthMiddleware enforces Bearer authentication via HETU_API_TOKEN and/or
// Keycloak OIDC JWT verification (OIDC_ISSUER_URL, e.g. http://keycloak.local:5080/realms/hetu).
func apiAuthMiddleware(next http.Handler) http.Handler {
	token := strings.TrimSpace(os.Getenv("HETU_API_TOKEN"))
	issuer := strings.TrimSpace(os.Getenv("OIDC_ISSUER_URL"))
	audience := strings.TrimSpace(os.Getenv("OIDC_AUDIENCE"))

	if token == "" && issuer == "" {
		log.Warn().Msg("SECURITY: neither HETU_API_TOKEN nor OIDC_ISSUER_URL is set — /api/v1/* endpoints are unauthenticated (set one outside localhost/VPN)")
		return next
	}

	var oidc *oidcVerifier
	if issuer != "" {
		oidc = newOIDCVerifier(issuer, audience)
		log.Info().Str("issuer", issuer).Msg("Keycloak / OIDC JWT authentication enabled")
	}
	if token != "" {
		log.Info().Msg("API Bearer token authentication enabled (HETU_API_TOKEN)")
	}
	expected := []byte(token)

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
		raw := strings.TrimPrefix(auth, "Bearer ")

		if token != "" && subtle.ConstantTimeCompare([]byte(raw), expected) == 1 {
			next.ServeHTTP(w, r)
			return
		}
		if oidc != nil {
			if _, err := oidc.verifyRS256(raw); err == nil {
				next.ServeHTTP(w, r)
				return
			}
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"invalid Bearer token"}}`))
	})
}
