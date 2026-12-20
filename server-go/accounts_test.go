package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSpendFreeThenCreditsThenLimit(t *testing.T) {
	dir := t.TempDir()
	st := NewAccountStore(dir, 2)
	a, err := st.Register()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := st.Spend(a.ID); err != nil {
			t.Fatalf("free spend %d: %v", i+1, err)
		}
	}
	if err := st.Spend(a.ID); !errors.Is(err, errNoDiagnostics) {
		t.Fatalf("third free spend: got %v, want errNoDiagnostics", err)
	}
	if got := st.FreeLeft(a.ID); got != 0 {
		t.Fatalf("free left: got %d, want 0", got)
	}
	if err := st.AddCredits(a.ID, 1); err != nil {
		t.Fatal(err)
	}
	if err := st.Spend(a.ID); err != nil {
		t.Fatalf("spend from credits: %v", err)
	}
	if err := st.Spend(a.ID); !errors.Is(err, errNoDiagnostics) {
		t.Fatalf("spend after credits: got %v, want errNoDiagnostics", err)
	}

	// Quota usage must survive a restart.
	st2 := NewAccountStore(dir, 2)
	a2, err := st2.ByToken(a.Token)
	if err != nil {
		t.Fatal(err)
	}
	if a2.FreeUsed != 2 || a2.Credits != 0 {
		t.Fatalf("reloaded account: freeUsed=%d credits=%d, want 2/0", a2.FreeUsed, a2.Credits)
	}
}

func TestSpendActiveSubscriptionDoesNotConsumeFree(t *testing.T) {
	st := NewAccountStore(t.TempDir(), 2)
	a, err := st.Register()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.GrantSubscription(a.ID, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if err := st.Spend(a.ID); err != nil {
			t.Fatalf("subscription spend %d: %v", i+1, err)
		}
	}
	if got := st.FreeLeft(a.ID); got != 0 {
		t.Fatalf("free left during subscription: got %d, want 0", got)
	}

	if err := st.GrantSubscription(a.ID, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := st.Spend(a.ID); err != nil {
			t.Fatalf("expired subscription free spend %d: %v", i+1, err)
		}
	}
	if err := st.Spend(a.ID); !errors.Is(err, errNoDiagnostics) {
		t.Fatalf("after expired subscription and free quota: got %v, want errNoDiagnostics", err)
	}
}

func TestRequireDiagnosticQuota(t *testing.T) {
	st := NewAccountStore(t.TempDir(), 1)
	a, err := st.Register()
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{accounts: st}

	// No account token -> 401.
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/report", nil)
	if _, ok := s.requireDiagnosticQuota(w, r); ok {
		t.Fatal("anonymous request must be rejected")
	}
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous status: got %d, want 401", w.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["code"] != "account_required" {
		t.Fatalf("anonymous code: got %q", body["code"])
	}

	// First diagnostic consumes the single free attempt.
	w = httptest.NewRecorder()
	r = httptest.NewRequest(http.MethodPost, "/v1/report", nil)
	r.Header.Set("X-Account-Token", a.Token)
	if id, ok := s.requireDiagnosticQuota(w, r); !ok || id != a.ID {
		t.Fatalf("first quota request failed: ok=%v id=%q body=%s", ok, id, w.Body.String())
	}

	// Second one hits the limit.
	w = httptest.NewRecorder()
	r = httptest.NewRequest(http.MethodPost, "/v1/report", nil)
	r.Header.Set("X-Account-Token", a.Token)
	if _, ok := s.requireDiagnosticQuota(w, r); ok {
		t.Fatal("second request must be rejected")
	}
	if w.Code != http.StatusPaymentRequired {
		t.Fatalf("limit status: got %d, want 402", w.Code)
	}
	body = nil
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["code"] != "limit" {
		t.Fatalf("limit code: got %q", body["code"])
	}
}
