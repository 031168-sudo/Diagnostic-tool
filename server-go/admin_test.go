package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAdminRoutes(t *testing.T) {
	s := &Server{cfg: Config{AdminToken: "admin-secret", AppToken: "apk-secret"}, limiter: newRateLimiter(0)}
	s.usage = NewUsageStore(t.TempDir(), Price{InMiss: 1})
	defer s.usage.Close()
	s.usage.RecordLLM("client-a", "session-a", "analysis", "test", Usage{PromptTokens: 100})
	mux := http.NewServeMux()
	s.registerAdmin(mux)
	for _, path := range []string{"/admin", "/admin/admin.js", "/admin/admin.css"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Security-Policy") == "" {
			t.Fatalf("%s: status=%d headers=%v", path, w.Code, w.Header())
		}
		if strings.Contains(w.Body.String(), "admin-secret") {
			t.Fatal("admin token exposed in static asset")
		}
	}
	for _, token := range []string{"", "apk-secret", "wrong", "admin-secret"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/v1/admin/usage", nil)
		r.Header.Set("X-Admin-Token", token)
		mux.ServeHTTP(w, r)
		want := 403
		if token == "admin-secret" {
			want = 200
		}
		if w.Code != want {
			t.Fatalf("token %q: got %d want %d", token, w.Code, want)
		}
		if want == 200 {
			var report struct {
				Accounts []AccountUsage `json:"accounts"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil || len(report.Accounts) != 1 || report.Accounts[0].AccountID != "client-a" {
				t.Fatalf("bad report: %s (%v)", w.Body.String(), err)
			}
		}
	}
	// No token configured must never grant access, including an empty header.
	s.cfg.AdminToken = ""
	for _, path := range []string{"/admin", "/v1/admin/usage"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code == 200 {
			t.Fatalf("disabled admin accessible at %s", path)
		}
	}
}

func TestAdminSession(t *testing.T) {
	s := &Server{cfg: Config{AdminToken: "secret"}}
	r := httptest.NewRequest("POST", "https://example.com/v1/admin/login", nil)
	r.Header.Set("X-Admin-Token", "secret")
	w := httptest.NewRecorder()
	s.handleAdminLogin(w, r)
	cookies := w.Result().Cookies()
	if w.Code != 200 || len(cookies) != 1 {
		t.Fatal("login failed")
	}
	c := cookies[0]
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.MaxAge != 30*24*60*60 {
		t.Fatalf("unsafe cookie: %+v", c)
	}
	r = httptest.NewRequest("GET", "https://example.com/v1/admin/usage", nil)
	r.AddCookie(c)
	if !s.adminSessionAllowed(r) {
		t.Fatal("session rejected")
	}
	s.cfg.AdminToken = "rotated"
	if s.adminSessionAllowed(r) {
		t.Fatal("rotation must invalidate session")
	}
	s.cfg.AdminToken = "secret"
	for _, value := range []string{c.Value + "tampered", "invalid", "1." + s.adminSignature("1")} {
		r = httptest.NewRequest("GET", "/", nil)
		r.AddCookie(&http.Cookie{Name: s.adminCookieName(), Value: value})
		if s.adminSessionAllowed(r) {
			t.Fatal("invalid cookie accepted")
		}
	}
	if !c.Expires.After(time.Now().Add(29 * 24 * time.Hour)) {
		t.Fatal("incorrect expiry")
	}
	w = httptest.NewRecorder()
	s.handleAdminLogout(w, httptest.NewRequest("POST", "/", nil))
	if w.Result().Cookies()[0].MaxAge != -1 {
		t.Fatal("logout must delete cookie")
	}
}

func TestAdminInsecureCookie(t *testing.T) {
	s := &Server{cfg: Config{AdminToken: "secret", AdminCookieInsecure: true}}
	r := httptest.NewRequest("POST", "http://192.168.1.22:44097/v1/admin/login", nil)
	r.Header.Set("X-Admin-Token", "secret")
	w := httptest.NewRecorder()
	s.handleAdminLogin(w, r)
	cookies := w.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatal("no cookie")
	}
	c := cookies[0]
	if c.Name != adminCookieTest || c.Secure || !c.HttpOnly {
		t.Fatalf("unexpected test cookie: %+v", c)
	}
	r = httptest.NewRequest("GET", "/", nil)
	r.AddCookie(c)
	if !s.adminSessionAllowed(r) {
		t.Fatal("test session rejected")
	}
}

func TestAdminGrant(t *testing.T) {
	dir := t.TempDir()
	s := &Server{cfg: Config{AdminToken: "secret"}, accounts: NewAccountStore(dir, defaultFreeDiagnostics), limiter: newRateLimiter(0)}
	a, err := s.accounts.Register()
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s.registerAdmin(mux)

	grant := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/v1/admin/grant", strings.NewReader(body))
		r.Header.Set("X-Admin-Token", "secret")
		mux.ServeHTTP(w, r)
		return w
	}

	// Without admin credentials the endpoint must refuse.
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("POST", "/v1/admin/grant", strings.NewReader(`{"accountId":"x","credits":1}`)))
	if w.Code != http.StatusForbidden {
		t.Fatalf("unauthorized grant status: got %d, want 403", w.Code)
	}

	// Bad payloads.
	if w := grant(`{"accountId":"` + a.ID + `"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("empty grant: got %d, want 400", w.Code)
	}
	if w := grant(fmt.Sprintf(`{"accountId":%q,"credits":-1}`, a.ID)); w.Code != http.StatusBadRequest {
		t.Fatalf("negative credits: got %d, want 400", w.Code)
	}
	if w := grant(`{"accountId":"missing","credits":1}`); w.Code != http.StatusNotFound {
		t.Fatalf("unknown account: got %d, want 404", w.Code)
	}

	// Grant credits and 30 days of subscription.
	w = grant(fmt.Sprintf(`{"accountId":%q,"credits":10,"subscriptionDays":30}`, a.ID))
	if w.Code != http.StatusOK {
		t.Fatalf("grant status: got %d body=%s", w.Code, w.Body.String())
	}
	var res grantResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Credits != 10 || res.SubscriptionUntil == "" || res.FreeLimit != defaultFreeDiagnostics {
		t.Fatalf("unexpected grant result: %+v", res)
	}
	firstUntil, err := time.Parse(time.RFC3339, res.SubscriptionUntil)
	if err != nil {
		t.Fatal(err)
	}
	if firstUntil.Before(time.Now().Add(29 * 24 * time.Hour)) {
		t.Fatalf("subscription too short: %v", firstUntil)
	}

	// Second grant extends the active subscription instead of restarting it.
	w = grant(fmt.Sprintf(`{"accountId":%q,"subscriptionDays":10}`, a.ID))
	if w.Code != http.StatusOK {
		t.Fatalf("extend status: got %d body=%s", w.Code, w.Body.String())
	}
	res = grantResult{}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	secondUntil, err := time.Parse(time.RFC3339, res.SubscriptionUntil)
	if err != nil {
		t.Fatal(err)
	}
	if diff := secondUntil.Sub(firstUntil); diff < 9*24*time.Hour || diff > 11*24*time.Hour {
		t.Fatalf("subscription not extended: first=%v second=%v", firstUntil, secondUntil)
	}

	// The grant must be persisted and visible through the account API.
	st2 := NewAccountStore(dir, defaultFreeDiagnostics)
	a2, err := st2.ByToken(a.Token)
	if err != nil {
		t.Fatal(err)
	}
	if a2.Credits != 10 || a2.SubscriptionUntil == "" {
		t.Fatalf("grant not persisted: %+v", a2)
	}
}

func TestAdminListsClientsWithoutUsage(t *testing.T) {
	dir := t.TempDir()
	s := &Server{cfg: Config{AdminToken: "secret"}, accounts: NewAccountStore(dir, defaultFreeDiagnostics), usage: NewUsageStore(dir, Price{})}
	defer s.usage.Close()
	a, err := s.accounts.Register()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.accounts.AddCredits(a.ID, 7); err != nil {
		t.Fatal(err)
	}
	b, err := s.accounts.Register()
	if err != nil {
		t.Fatal(err)
	}
	s.usage.RecordLLM(b.ID, "s", "chat", "test", Usage{PromptTokens: 10})
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/v1/admin/usage?from=2000-01-01&to=2000-01-02", nil)
	r.Header.Set("X-Admin-Token", "secret")
	s.handleAdminUsage(w, r)
	var report struct {
		Accounts []AccountUsage `json:"accounts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if w.Code != 200 || len(report.Accounts) != 2 {
		t.Fatalf("unexpected report: %s", w.Body.String())
	}
	for _, client := range report.Accounts {
		if !client.Registered || client.CreatedAt == "" || client.Totals.Calls != 0 {
			t.Fatalf("invalid client: %+v", client)
		}
		if client.AccountID == a.ID && client.Credits != 7 {
			t.Fatalf("credits: %d", client.Credits)
		}
	}
	for _, token := range []string{a.Token, b.Token, `"token":`} {
		if strings.Contains(w.Body.String(), token) {
			t.Fatal("authentication token leaked in client list")
		}
	}
}
