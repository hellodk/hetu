package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newTestSetup(t *testing.T) (*SetupAPI, *http.ServeMux, string) {
	t.Helper()
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "initialAdminToken")
	t.Setenv("HETU_SETUP_TOKEN", "")
	t.Setenv("HETU_SKIP_SETUP", "")
	t.Setenv("HETU_SETUP_TOKEN_FILE", tokenFile)

	a := &Analyzer{
		config: Config{
			ClusterID:    "default",
			CollectorURL: "http://collector:8080",
			LLMBackend:   "ollama",
		},
		configStore: &FileConfigStore{Path: filepath.Join(dir, "runtime.yaml")},
	}
	s := NewSetupAPI(a)
	mux := http.NewServeMux()
	s.RegisterRoutes(mux)
	return s, mux, tokenFile
}

func TestSetupAPI_GeneratesRestrictedTokenFileAndDoesNotLeakInStatus(t *testing.T) {
	s, mux, tokenFile := newTestSetup(t)

	info, err := os.Stat(tokenFile)
	if err != nil {
		t.Fatalf("expected token file to exist: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected token file mode 0600, got %o", info.Mode().Perm())
	}

	raw, _ := os.ReadFile(tokenFile)
	tok := strings.TrimSpace(string(raw))
	if tok == "" || tok != s.token {
		t.Fatalf("token file content mismatch")
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/setup/status", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), tok) {
		t.Fatalf("status endpoint leaked setup token")
	}
}

func TestSetupAPI_VerifyRejectsInvalidAndAcceptsValidToken(t *testing.T) {
	s, mux, _ := newTestSetup(t)

	badBody, _ := json.Marshal(map[string]string{"token": "wrong-token"})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/setup/verify", bytes.NewReader(badBody)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong token, got %d", rec.Code)
	}

	goodBody, _ := json.Marshal(map[string]string{"token": s.token})
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/api/v1/setup/verify", bytes.NewReader(goodBody)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid token, got %d: %s", rec2.Code, rec2.Body.String())
	}
}

func TestSetupAPI_CompleteRequiresMandatoryAllowsOptionalBlankAndInvalidatesToken(t *testing.T) {
	s, mux, tokenFile := newTestSetup(t)
	tok := s.token

	// Missing mandatory fields -> 400
	missing := map[string]string{"clusterName": "prod-cluster"}
	body, _ := json.Marshal(missing)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/setup/complete", bytes.NewReader(body))
	req.Header.Set(setupTokenHeader, tok)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing mandatory fields, got %d", rec.Code)
	}

	// Only mandatory fields populated, all optional fields blank -> 200
	valid := map[string]string{
		"clusterName":  "prod-cluster",
		"environment":  "production",
		"collectorUrl": "http://collector:8080",
	}
	body2, _ := json.Marshal(valid)
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/setup/complete", bytes.NewReader(body2))
	req2.Header.Set(setupTokenHeader, tok)
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 completing setup with mandatory fields only, got %d: %s", rec2.Code, rec2.Body.String())
	}

	// Token file deleted
	if _, err := os.Stat(tokenFile); !os.IsNotExist(err) {
		t.Fatalf("expected token file to be removed after setup completion")
	}

	// Persisted in ConfigStore
	raw, found, err := s.analyzer.configStore.Get(context.Background())
	if err != nil || !found || !strings.Contains(raw, "completed: true") {
		t.Fatalf("expected setup.completed persisted in configStore, got found=%v err=%v raw=%q", found, err, raw)
	}

	// Second attempt -> 409 Conflict
	req3 := httptest.NewRequest(http.MethodPost, "/api/v1/setup/complete", bytes.NewReader(body2))
	req3.Header.Set(setupTokenHeader, tok)
	rec3 := httptest.NewRecorder()
	mux.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusConflict {
		t.Fatalf("expected 409 after setup already completed, got %d", rec3.Code)
	}
}

func TestSetupAPI_LLMDiscoverHandlesAuthAndListsModels(t *testing.T) {
	s, mux, _ := newTestSetup(t)
	tok := s.token

	// Mock Ollama server returning models without auth
	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			_, _ = w.Write([]byte(`{"models":[{"name":"qwen3:8b"},{"name":"llama3:latest"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer ollamaSrv.Close()

	body, _ := json.Marshal(map[string]string{"endpoint": ollamaSrv.URL})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/setup/llm/discover", bytes.NewReader(body))
	req.Header.Set(setupTokenHeader, tok)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var res map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if res["ok"] != true || res["authRequired"] != false || res["provider"] != "ollama" {
		t.Fatalf("unexpected ollama discover response: %v", res)
	}

	// Mock OpenAI-compatible server requiring Bearer auth
	oaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			if r.Header.Get("Authorization") != "Bearer secret-key" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4o"},{"id":"gpt-4o-mini"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer oaiSrv.Close()

	// Without key -> authRequired: true
	body2, _ := json.Marshal(map[string]string{"endpoint": oaiSrv.URL + "/v1"})
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/setup/llm/discover", bytes.NewReader(body2))
	req2.Header.Set(setupTokenHeader, tok)
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, req2)
	var res2 map[string]any
	_ = json.Unmarshal(rec2.Body.Bytes(), &res2)
	if res2["ok"] != false || res2["authRequired"] != true {
		t.Fatalf("expected authRequired=true without key, got: %v", res2)
	}

	// With key -> ok: true + models
	body3, _ := json.Marshal(map[string]string{"endpoint": oaiSrv.URL + "/v1", "apiKey": "secret-key"})
	req3 := httptest.NewRequest(http.MethodPost, "/api/v1/setup/llm/discover", bytes.NewReader(body3))
	req3.Header.Set(setupTokenHeader, tok)
	rec3 := httptest.NewRecorder()
	mux.ServeHTTP(rec3, req3)
	var res3 map[string]any
	_ = json.Unmarshal(rec3.Body.Bytes(), &res3)
	if res3["ok"] != true || res3["provider"] != "openai" {
		t.Fatalf("expected ok=true openai with valid key, got: %v", res3)
	}
}
