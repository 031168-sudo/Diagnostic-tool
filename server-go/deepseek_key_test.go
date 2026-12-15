package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeepSeekKeyFileOverride(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "deepseek_key")

	d := NewDeepSeek("https://api.deepseek.com", "sk-env-key-0001", "deepseek-chat", keyFile)
	if got := d.Key(); got != "sk-env-key-0001" {
		t.Fatalf("initial key = %q", got)
	}
	if masked, source := d.KeyStatus(); source != "env" || masked != "sk-…0001" {
		t.Fatalf("status = %q, %q", masked, source)
	}

	if err := d.SetKey("sk-new-key-12345678"); err != nil {
		t.Fatal(err)
	}
	if got := d.Key(); got != "sk-new-key-12345678" {
		t.Fatalf("updated key = %q", got)
	}
	b, err := os.ReadFile(keyFile)
	if err != nil || strings.TrimSpace(string(b)) != "sk-new-key-12345678" {
		t.Fatalf("key file = %q, %v", b, err)
	}

	// A persisted key must win over the environment on restart.
	reloaded := NewDeepSeek("https://api.deepseek.com", "sk-env-key-0001", "deepseek-chat", keyFile)
	if got := reloaded.Key(); got != "sk-new-key-12345678" {
		t.Fatalf("reloaded key = %q", got)
	}
	// An empty override file falls back to the environment.
	if err := os.WriteFile(keyFile, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fallback := NewDeepSeek("https://api.deepseek.com", "sk-env-key-0001", "deepseek-chat", keyFile)
	if got := fallback.Key(); got != "sk-env-key-0001" {
		t.Fatalf("fallback key = %q", got)
	}
}

func TestAdminLLMKeyHandlers(t *testing.T) {
	dir := t.TempDir()
	s := &Server{
		cfg: Config{AdminToken: "secret"},
		ds:  NewDeepSeek("https://api.deepseek.com", "sk-old-key-0001", "deepseek-chat", filepath.Join(dir, "deepseek_key")),
		keyValidator: func(_ context.Context, key string) error {
			if key == "sk-rejected-0001" {
				return errKeyRejected
			}
			return nil
		},
	}
	mux := http.NewServeMux()
	s.registerAdmin(mux)

	get := func(token string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/v1/admin/llm-key", nil)
		if token != "" {
			r.Header.Set("X-Admin-Token", token)
		}
		mux.ServeHTTP(w, r)
		return w
	}
	post := func(token, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/v1/admin/llm-key", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if token != "" {
			r.Header.Set("X-Admin-Token", token)
		}
		mux.ServeHTTP(w, r)
		return w
	}

	if got := get("").Code; got != 403 {
		t.Fatalf("unauthorized GET = %d", got)
	}
	if got := post("", `{"key":"sk-new-key-12345678"}`).Code; got != 403 {
		t.Fatalf("unauthorized POST = %d", got)
	}
	if got := post("secret", `{"key":"sk-rejected-0001"}`); got.Code != 400 || !strings.Contains(got.Body.String(), "отклонил") {
		t.Fatalf("rejected key = %d %s", got.Code, got.Body.String())
	}
	if got := post("secret", `{"key":"short"}`).Code; got != 400 {
		t.Fatalf("short key = %d", got)
	}

	w := post("secret", `{"key":"sk-new-key-12345678"}`)
	if w.Code != 200 {
		t.Fatalf("save key = %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "sk-new-key-12345678") {
		t.Fatal("full key leaked in response")
	}
	var status llmKeyStatus
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if !status.Configured || status.Source != "file" || status.Masked != "sk-…5678" {
		t.Fatalf("status = %+v", status)
	}
	if s.ds.Key() != "sk-new-key-12345678" {
		t.Fatal("key was not applied")
	}

	gw := get("secret")
	if gw.Code != 200 || strings.Contains(gw.Body.String(), "sk-new-key-12345678") {
		t.Fatalf("GET after save = %d %s", gw.Code, gw.Body.String())
	}
}
