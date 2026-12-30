package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	sigsyaml "sigs.k8s.io/yaml"
)

const (
	setupTokenBytes      = 16 // 32 hex characters
	setupMaxFailedTries  = 5
	setupLockoutDuration = 5 * time.Minute
	setupProbeTimeout    = 5 * time.Second
	setupTokenHeader     = "X-Setup-Token"
	setupTokenFileName   = "initialAdminToken"
)

var validSetupEnvironments = map[string]bool{
	"development": true,
	"staging":     true,
	"production":  true,
}

// SetupAPI manages the Jenkins-style one-time bootstrap token and Zabbix-style
// guided setup wizard endpoints.
type SetupAPI struct {
	analyzer  *Analyzer
	mu        sync.RWMutex
	token     string
	tokenPath string
	completed bool
	failed    int
	lockedTil time.Time
	client    *http.Client
}

type setupErrorBody struct {
	Error setupErrorDetail `json:"error"`
}

type setupErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type setupStatusResponse struct {
	Required      bool              `json:"required"`
	Completed     bool              `json:"completed"`
	TokenHintPath string            `json:"tokenHintPath,omitempty"`
	StoreLocation string            `json:"storeLocation,omitempty"`
	Defaults      map[string]string `json:"defaults"`
}

type setupCompleteRequest struct {
	Token           string `json:"token,omitempty"`
	ClusterName     string `json:"clusterName"`
	Environment     string `json:"environment"`
	CollectorURL    string `json:"collectorUrl"`
	PrometheusURL   string `json:"prometheusUrl,omitempty"`
	QdrantURL       string `json:"qdrantUrl,omitempty"`
	LLMProvider     string `json:"llmProvider,omitempty"`
	LLMEndpoint     string `json:"llmEndpoint,omitempty"`
	LLMModel        string `json:"llmModel,omitempty"`
	LLMAPIKey       string `json:"llmApiKey,omitempty"`
	AlertWebhookURL string `json:"alertWebhookUrl,omitempty"`
	SlackWebhookURL string `json:"slackWebhookUrl,omitempty"`
}

type setupTestRequest struct {
	Token    string `json:"token,omitempty"`
	Target   string `json:"target"`
	Endpoint string `json:"endpoint"`
}

// NewSetupAPI initializes setup state from ConfigStore and creates a one-time
// bootstrap token (Jenkins initialAdminPassword pattern) when setup has not yet
// completed.
func NewSetupAPI(a *Analyzer) *SetupAPI {
	s := &SetupAPI{
		analyzer: a,
		client:   &http.Client{Timeout: setupProbeTimeout},
	}
	if a != nil && a.configStore != nil {
		s.tokenPath = defaultSetupTokenPath(a.configStore.Location())
	} else {
		s.tokenPath = defaultSetupTokenPath(DefaultRuntimeOverridePath())
	}

	if strings.EqualFold(strings.TrimSpace(os.Getenv("HETU_SKIP_SETUP")), "true") {
		s.completed = true
		return s
	}
	if s.isPersistedComplete(context.Background()) {
		s.completed = true
		return s
	}

	token := strings.TrimSpace(os.Getenv("HETU_SETUP_TOKEN"))
	if token == "" {
		generated, err := generateSetupToken()
		if err != nil {
			log.Error().Err(err).Msg("Failed to generate setup token")
			return s
		}
		token = generated
	}
	s.token = token

	if err := writeSetupTokenFile(s.tokenPath, token); err != nil {
		log.Warn().Err(err).Str("path", s.tokenPath).Msg("Failed to write setup token file")
	}

	log.Info().
		Str("tokenFile", s.tokenPath).
		Msg("===================================================================")
	log.Info().Msg("Hetu initial setup is required (Zabbix-style wizard at /setup).")
	log.Info().Str("setupToken", token).Msg("One-time setup token (keep secret, deleted once setup completes)")
	log.Info().
		Str("tokenFile", s.tokenPath).
		Msg("===================================================================")

	return s
}

func defaultSetupTokenPath(storeLocation string) string {
	if p := strings.TrimSpace(os.Getenv("HETU_SETUP_TOKEN_FILE")); p != "" {
		return p
	}
	if strings.Contains(storeLocation, string(filepath.Separator)) {
		return filepath.Join(filepath.Dir(storeLocation), setupTokenFileName)
	}
	return filepath.Join(os.TempDir(), "hetu-"+setupTokenFileName)
}

func generateSetupToken() (string, error) {
	b := make([]byte, setupTokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func writeSetupTokenFile(path, token string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("empty token path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(token+"\n"), 0o600)
}

func (s *SetupAPI) isPersistedComplete(ctx context.Context) bool {
	if s.analyzer == nil || s.analyzer.configStore == nil {
		return false
	}
	raw, found, err := s.analyzer.configStore.Get(ctx)
	if err != nil || !found || strings.TrimSpace(raw) == "" {
		return false
	}
	var doc map[string]any
	if err := sigsyaml.Unmarshal([]byte(raw), &doc); err != nil {
		return false
	}
	setupSec, ok := doc["setup"].(map[string]any)
	if !ok {
		return false
	}
	done, ok := setupSec["completed"].(bool)
	return ok && done
}

func (s *SetupAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/setup/status", s.handleStatus)
	mux.HandleFunc("POST /api/v1/setup/verify", s.handleVerify)
	mux.HandleFunc("POST /api/v1/setup/test", s.handleTest)
	mux.HandleFunc("POST /api/v1/setup/llm/discover", s.handleLLMDiscover)
	mux.HandleFunc("POST /api/v1/setup/complete", s.handleComplete)
}

func writeSetupJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeSetupError(w http.ResponseWriter, status int, code, message string) {
	writeSetupJSON(w, status, setupErrorBody{
		Error: setupErrorDetail{Code: code, Message: message},
	})
}

func (s *SetupAPI) checkToken(r *http.Request, bodyToken string) (int, string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.completed {
		return http.StatusConflict, "setup_completed", "Setup has already been completed"
	}
	if time.Now().Before(s.lockedTil) {
		return http.StatusTooManyRequests, "setup_locked", "Too many invalid setup token attempts; try again later"
	}

	candidate := strings.TrimSpace(r.Header.Get(setupTokenHeader))
	if candidate == "" {
		candidate = strings.TrimSpace(bodyToken)
	}
	if candidate == "" || s.token == "" {
		return http.StatusUnauthorized, "invalid_token", "A valid one-time setup token is required"
	}
	if subtle.ConstantTimeCompare([]byte(candidate), []byte(s.token)) != 1 {
		s.failed++
		if s.failed >= setupMaxFailedTries {
			s.lockedTil = time.Now().Add(setupLockoutDuration)
			s.failed = 0
		}
		return http.StatusUnauthorized, "invalid_token", "Invalid setup token"
	}
	s.failed = 0
	return 0, "", ""
}

func (s *SetupAPI) handleStatus(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	completed := s.completed
	tokenHint := s.tokenPath
	s.mu.RUnlock()

	storeLoc := ""
	defaults := map[string]string{
		"clusterName":  "",
		"environment":  "production",
		"collectorUrl": "",
		"llmProvider":  "ollama",
		"llmEndpoint":  "",
		"llmModel":     "",
	}
	if s.analyzer != nil {
		if s.analyzer.configStore != nil {
			storeLoc = s.analyzer.configStore.Location()
		}
		s.analyzer.configMu.RLock()
		defaults["clusterName"] = s.analyzer.config.ClusterID
		defaults["collectorUrl"] = s.analyzer.config.CollectorURL
		defaults["llmProvider"] = s.analyzer.config.LLMBackend
		defaults["llmEndpoint"] = s.analyzer.config.LLMEndpoint
		defaults["llmModel"] = s.analyzer.config.LLMModel
		s.analyzer.configMu.RUnlock()
	}

	resp := setupStatusResponse{
		Required:      !completed,
		Completed:     completed,
		StoreLocation: storeLoc,
		Defaults:      defaults,
	}
	if !completed {
		resp.TokenHintPath = tokenHint
	}
	writeSetupJSON(w, http.StatusOK, resp)
}

func (s *SetupAPI) handleVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeSetupError(w, http.StatusBadRequest, "invalid_json", "Invalid JSON payload")
		return
	}
	if status, code, msg := s.checkToken(r, req.Token); status != 0 {
		writeSetupError(w, status, code, msg)
		return
	}
	writeSetupJSON(w, http.StatusOK, map[string]bool{"valid": true})
}

func validateHTTPURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return errors.New("must be a valid URL with host")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("must use http or https scheme")
	}
	return nil
}

func probePathForTarget(target string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(target)) {
	case "collector":
		return "/healthz", nil
	case "prometheus":
		return "/-/healthy", nil
	case "qdrant":
		return "/healthz", nil
	case "llm":
		return "/api/tags", nil
	default:
		return "", fmt.Errorf("unsupported test target %q", target)
	}
}

func (s *SetupAPI) handleTest(w http.ResponseWriter, r *http.Request) {
	var req setupTestRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeSetupError(w, http.StatusBadRequest, "invalid_json", "Invalid JSON payload")
		return
	}
	if status, code, msg := s.checkToken(r, req.Token); status != 0 {
		writeSetupError(w, status, code, msg)
		return
	}
	if err := validateHTTPURL(req.Endpoint); err != nil {
		writeSetupError(w, http.StatusBadRequest, "invalid_endpoint", err.Error())
		return
	}
	if strings.EqualFold(strings.TrimSpace(req.Target), "llm") {
		s.probeAndRespondLLM(r.Context(), w, req.Endpoint, "")
		return
	}
	probePath, err := probePathForTarget(req.Target)
	if err != nil {
		writeSetupError(w, http.StatusBadRequest, "invalid_target", err.Error())
		return
	}

	probeURL := strings.TrimRight(strings.TrimSpace(req.Endpoint), "/") + probePath
	start := time.Now()
	httpReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, probeURL, nil)
	if err != nil {
		writeSetupError(w, http.StatusBadRequest, "invalid_endpoint", err.Error())
		return
	}
	resp, err := s.client.Do(httpReq)
	latencyMs := time.Since(start).Milliseconds()
	if err != nil {
		writeSetupJSON(w, http.StatusOK, map[string]any{
			"ok":        false,
			"latencyMs": latencyMs,
			"message":   err.Error(),
		})
		return
	}
	defer resp.Body.Close()

	ok := resp.StatusCode >= 200 && resp.StatusCode < 400
	writeSetupJSON(w, http.StatusOK, map[string]any{
		"ok":        ok,
		"status":    resp.StatusCode,
		"latencyMs": latencyMs,
		"message":   fmt.Sprintf("HTTP %d", resp.StatusCode),
	})
}

func (s *SetupAPI) handleLLMDiscover(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token    string `json:"token,omitempty"`
		Endpoint string `json:"endpoint"`
		APIKey   string `json:"apiKey,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeSetupError(w, http.StatusBadRequest, "invalid_json", "Invalid JSON payload")
		return
	}
	if status, code, msg := s.checkToken(r, req.Token); status != 0 {
		writeSetupError(w, status, code, msg)
		return
	}
	if err := validateHTTPURL(req.Endpoint); err != nil {
		writeSetupError(w, http.StatusBadRequest, "invalid_endpoint", err.Error())
		return
	}
	s.probeAndRespondLLM(r.Context(), w, req.Endpoint, req.APIKey)
}

func llmProbeURLs(endpoint string) []struct {
	url      string
	provider string
} {
	trimmed := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	base := strings.TrimSuffix(trimmed, "/v1")
	if strings.HasSuffix(trimmed, "/v1") {
		return []struct {
			url      string
			provider string
		}{
			{url: trimmed + "/models", provider: "openai"},
			{url: base + "/api/tags", provider: "ollama"},
		}
	}
	return []struct {
		url      string
		provider string
	}{
		{url: base + "/api/tags", provider: "ollama"},
		{url: base + "/v1/models", provider: "openai"},
	}
}

func parseDiscoveredModels(provider string, body []byte) []string {
	if provider == "ollama" {
		var resp struct {
			Models []struct {
				Name string `json:"name"`
			} `json:"models"`
		}
		if err := json.Unmarshal(body, &resp); err == nil && len(resp.Models) > 0 {
			out := make([]string, 0, len(resp.Models))
			for _, m := range resp.Models {
				if strings.TrimSpace(m.Name) != "" {
					out = append(out, m.Name)
				}
			}
			return out
		}
	}
	var oai struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &oai); err == nil && len(oai.Data) > 0 {
		out := make([]string, 0, len(oai.Data))
		for _, m := range oai.Data {
			if strings.TrimSpace(m.ID) != "" {
				out = append(out, m.ID)
			}
		}
		return out
	}
	return nil
}

func (s *SetupAPI) probeAndRespondLLM(ctx context.Context, w http.ResponseWriter, endpoint, apiKey string) {
	start := time.Now()
	candidates := llmProbeURLs(endpoint)
	var lastErr error
	var lastStatus int

	for _, c := range candidates {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
		if err != nil {
			lastErr = err
			continue
		}
		if strings.TrimSpace(apiKey) != "" {
			req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
		}
		resp, err := s.client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		lastStatus = resp.StatusCode
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(http.MaxBytesReader(nil, resp.Body, 1<<20))
		resp.Body.Close()

		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			writeSetupJSON(w, http.StatusOK, map[string]any{
				"ok":           false,
				"authRequired": true,
				"status":       resp.StatusCode,
				"provider":     c.provider,
				"latencyMs":    time.Since(start).Milliseconds(),
				"message":      fmt.Sprintf("Authentication/authorization required (HTTP %d)", resp.StatusCode),
			})
			return
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			models := parseDiscoveredModels(c.provider, buf.Bytes())
			writeSetupJSON(w, http.StatusOK, map[string]any{
				"ok":           true,
				"authRequired": false,
				"status":       resp.StatusCode,
				"provider":     c.provider,
				"models":       models,
				"latencyMs":    time.Since(start).Milliseconds(),
				"message":      fmt.Sprintf("Connected (%d models)", len(models)),
			})
			return
		}
	}

	msg := fmt.Sprintf("HTTP %d", lastStatus)
	if lastErr != nil && lastStatus == 0 {
		msg = lastErr.Error()
	}
	writeSetupJSON(w, http.StatusOK, map[string]any{
		"ok":           false,
		"authRequired": false,
		"status":       lastStatus,
		"latencyMs":    time.Since(start).Milliseconds(),
		"message":      msg,
	})
}

func validateSetupComplete(req setupCompleteRequest) error {
	if strings.TrimSpace(req.ClusterName) == "" {
		return errors.New("clusterName is required")
	}
	env := strings.ToLower(strings.TrimSpace(req.Environment))
	if !validSetupEnvironments[env] {
		return errors.New("environment must be one of: development, staging, production")
	}
	if err := validateHTTPURL(req.CollectorURL); err != nil {
		return fmt.Errorf("collectorUrl %w", err)
	}
	for name, val := range map[string]string{
		"prometheusUrl":   req.PrometheusURL,
		"qdrantUrl":       req.QdrantURL,
		"llmEndpoint":     req.LLMEndpoint,
		"alertWebhookUrl": req.AlertWebhookURL,
		"slackWebhookUrl": req.SlackWebhookURL,
	} {
		if strings.TrimSpace(val) == "" {
			continue
		}
		if err := validateHTTPURL(val); err != nil {
			return fmt.Errorf("%s %w", name, err)
		}
	}
	return nil
}

func (s *SetupAPI) handleComplete(w http.ResponseWriter, r *http.Request) {
	var req setupCompleteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeSetupError(w, http.StatusBadRequest, "invalid_json", "Invalid JSON payload")
		return
	}
	if status, code, msg := s.checkToken(r, req.Token); status != 0 {
		writeSetupError(w, status, code, msg)
		return
	}
	if err := validateSetupComplete(req); err != nil {
		writeSetupError(w, http.StatusBadRequest, "validation_error", err.Error())
		return
	}

	patch := buildSetupOverridePatch(req)
	if s.analyzer != nil {
		s.applyLiveSetup(req)
		s.analyzer.persistOverridePatch(r.Context(), patch)
	}

	s.mu.Lock()
	s.completed = true
	s.token = ""
	tokenPath := s.tokenPath
	s.mu.Unlock()

	if tokenPath != "" {
		if err := os.Remove(tokenPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Warn().Err(err).Str("path", tokenPath).Msg("Failed to remove consumed setup token file")
		}
	}

	log.Info().
		Str("cluster", strings.TrimSpace(req.ClusterName)).
		Str("environment", strings.ToLower(strings.TrimSpace(req.Environment))).
		Msg("Initial setup completed and one-time token invalidated")

	writeSetupJSON(w, http.StatusOK, map[string]any{
		"completed": true,
		"required":  false,
	})
}

func (s *SetupAPI) applyLiveSetup(req setupCompleteRequest) {
	s.analyzer.configMu.Lock()
	s.analyzer.config.ClusterID = strings.TrimSpace(req.ClusterName)
	s.analyzer.config.CollectorURL = strings.TrimSpace(req.CollectorURL)
	if strings.TrimSpace(req.LLMProvider) != "" {
		s.analyzer.config.LLMBackend = strings.TrimSpace(req.LLMProvider)
	}
	if strings.TrimSpace(req.LLMEndpoint) != "" {
		s.analyzer.config.LLMEndpoint = strings.TrimSpace(req.LLMEndpoint)
	}
	if strings.TrimSpace(req.LLMModel) != "" {
		s.analyzer.config.LLMModel = strings.TrimSpace(req.LLMModel)
	}
	if strings.TrimSpace(req.LLMAPIKey) != "" {
		s.analyzer.config.LLMAPIKey = strings.TrimSpace(req.LLMAPIKey)
	}
	s.analyzer.configMu.Unlock()

	if strings.TrimSpace(req.LLMAPIKey) != "" {
		if err := persistAPIKeyToSecret(strings.TrimSpace(req.LLMAPIKey)); err != nil {
			log.Warn().Err(err).Str("secret", llmAPIKeySecretName).Msg("Failed to persist LLM API key secret during setup")
		}
	}
}

func buildSetupOverridePatch(req setupCompleteRequest) map[string]any {
	patch := map[string]any{
		"setup": map[string]any{
			"completed":   true,
			"completedAt": time.Now().UTC().Format(time.RFC3339),
		},
		"cluster": map[string]any{
			"name":        strings.TrimSpace(req.ClusterName),
			"environment": strings.ToLower(strings.TrimSpace(req.Environment)),
		},
		"collector": map[string]any{
			"url": strings.TrimSpace(req.CollectorURL),
		},
	}

	if v := strings.TrimSpace(req.PrometheusURL); v != "" {
		patch["telemetry"] = map[string]any{"prometheusUrl": v}
	}
	if v := strings.TrimSpace(req.QdrantURL); v != "" {
		patch["vectorStore"] = map[string]any{"url": v}
	}

	llm := map[string]any{}
	if v := strings.TrimSpace(req.LLMProvider); v != "" {
		llm["provider"] = v
	}
	if v := strings.TrimSpace(req.LLMEndpoint); v != "" {
		llm["endpoint"] = v
	}
	if v := strings.TrimSpace(req.LLMModel); v != "" {
		llm["model"] = v
	}
	if len(llm) > 0 {
		patch["llm"] = llm
	}

	alerting := map[string]any{}
	if v := strings.TrimSpace(req.AlertWebhookURL); v != "" {
		alerting["webhookUrl"] = v
	}
	if v := strings.TrimSpace(req.SlackWebhookURL); v != "" {
		alerting["slackWebhookUrl"] = v
	}
	if len(alerting) > 0 {
		patch["alerting"] = alerting
	}

	return patch
}
