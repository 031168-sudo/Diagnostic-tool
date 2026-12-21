package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newRuStoreTestServer(t *testing.T) (*Server, []byte) {
	t.Helper()
	dir := t.TempDir()
	key := bytes.Repeat([]byte{0x2a}, 32)
	s := &Server{
		cfg: Config{
			RuStoreKey:         base64.StdEncoding.EncodeToString(key),
			RuStoreAppID:       "12345",
			RuStorePackProduct: "pack10",
			RuStorePackCredits: 10,
			RuStoreProProduct:  "pro_month",
			RuStoreProDays:     30,
		},
		accounts:  NewAccountStore(dir, defaultFreeDiagnostics),
		purchases: NewPurchaseStore(dir),
	}
	return s, key
}

func ruStoreNotifyBody(t *testing.T, key []byte, notifID, notifType string, appID any, data map[string]any) string {
	t.Helper()
	dataJSON, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	inner, err := json.Marshal(map[string]any{
		"notification_type": notifType,
		"app_id":            appID,
		"data":              string(dataJSON),
	})
	if err != nil {
		t.Fatal(err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	iv := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
	encrypted := append(append([]byte{}, iv...), gcm.Seal(nil, iv, inner, nil)...)
	body, err := json.Marshal(ruStoreEnvelope{
		ID:        notifID,
		Timestamp: "2026-01-01T00:00:00.000+0000",
		Payload:   base64.StdEncoding.EncodeToString(encrypted),
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func postRuStoreNotify(s *Server, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/rustore/notify", strings.NewReader(body))
	s.handleRuStoreNotify(w, r)
	return w
}

func TestRuStoreInvoiceConfirmedGrantsOnce(t *testing.T) {
	s, key := newRuStoreTestServer(t)
	a, err := s.accounts.Register()
	if err != nil {
		t.Fatal(err)
	}
	data := map[string]any{
		"product_code":       "pack10",
		"status_new":         "CONFIRMED",
		"status_old":         "PAID",
		"change_status_time": "2026-01-01T00:00:00Z",
		"purchase_token":     "111.123",
		"invoice_id":         "inv-1",
		"order_id":           "ord-1",
		"purchase_id":        "pur-1",
		"developer_payload":  a.ID,
	}
	body := ruStoreNotifyBody(t, key, "notif-1", "INVOICE_STATUS", 12345, data)
	if w := postRuStoreNotify(s, body); w.Code != http.StatusOK {
		t.Fatalf("first notify: status=%d body=%s", w.Code, w.Body.String())
	}
	acc, err := s.accounts.ByToken(a.Token)
	if err != nil {
		t.Fatal(err)
	}
	if acc.Credits != 10 {
		t.Fatalf("credits after confirmed: got %d, want 10", acc.Credits)
	}
	// Duplicate delivery must not grant again.
	if w := postRuStoreNotify(s, body); w.Code != http.StatusOK {
		t.Fatalf("duplicate notify: status=%d body=%s", w.Code, w.Body.String())
	}
	acc, _ = s.accounts.ByToken(a.Token)
	if acc.Credits != 10 {
		t.Fatalf("credits after duplicate: got %d, want 10", acc.Credits)
	}
	rec, ok := s.purchases.Get("invoice:pur-1")
	if !ok || !rec.Applied || rec.Credits != 10 || rec.Kind != "invoice" || rec.Status != "CONFIRMED" || rec.Environment != "prod" || rec.InvoiceID != "inv-1" {
		t.Fatalf("bad purchase record: %+v", rec)
	}
}

func TestRuStoreInvoicePaidHoldDoesNotGrant(t *testing.T) {
	s, key := newRuStoreTestServer(t)
	a, err := s.accounts.Register()
	if err != nil {
		t.Fatal(err)
	}
	data := map[string]any{
		"product_code":      "pack10",
		"status_new":        "PAID",
		"purchase_id":       "pur-hold",
		"developer_payload": a.ID,
	}
	body := ruStoreNotifyBody(t, key, "notif-hold", "INVOICE_STATUS", 12345, data)
	if w := postRuStoreNotify(s, body); w.Code != http.StatusOK {
		t.Fatalf("hold notify: status=%d body=%s", w.Code, w.Body.String())
	}
	acc, _ := s.accounts.ByToken(a.Token)
	if acc.Credits != 0 {
		t.Fatalf("PAID hold must not grant credits: got %d", acc.Credits)
	}
	rec, ok := s.purchases.Get("invoice:pur-hold")
	if !ok || rec.Applied || rec.Status != "PAID" {
		t.Fatalf("bad hold purchase record: %+v", rec)
	}

	// Later CONFIRMED for the same purchase grants exactly once.
	data["status_new"] = "CONFIRMED"
	body = ruStoreNotifyBody(t, key, "notif-confirm", "INVOICE_STATUS", 12345, data)
	if w := postRuStoreNotify(s, body); w.Code != http.StatusOK {
		t.Fatalf("confirm notify: status=%d body=%s", w.Code, w.Body.String())
	}
	acc, _ = s.accounts.ByToken(a.Token)
	if acc.Credits != 10 {
		t.Fatalf("credits after confirm: got %d, want 10", acc.Credits)
	}
}

func TestRuStoreSubscriptionActivatesAndRenews(t *testing.T) {
	s, key := newRuStoreTestServer(t)
	a, err := s.accounts.Register()
	if err != nil {
		t.Fatal(err)
	}
	activated := map[string]any{
		"product_code":            "pro_month",
		"event_time":              "2026-01-01T10:00:00.000Z",
		"subscription_event_type": "ACTIVATED",
		"status_new":              "ACTIVE",
		"period_new":              "MAIN",
		"autorenewing":            true,
		"invoice_id":              "inv-s1",
		"order_id":                "ord-s1",
		"purchase_id":             "sub-pur-1",
		"developer_payload":       a.ID,
	}
	body := ruStoreNotifyBody(t, key, "sub-notif-1", "SUBSCRIPTION_EVENT", 12345, activated)
	if w := postRuStoreNotify(s, body); w.Code != http.StatusOK {
		t.Fatalf("activate notify: status=%d body=%s", w.Code, w.Body.String())
	}
	acc, _ := s.accounts.ByToken(a.Token)
	until, err := time.Parse(time.RFC3339, acc.SubscriptionUntil)
	if err != nil || until.Before(time.Now().Add(29*24*time.Hour)) {
		t.Fatalf("subscription not activated: %q (%v)", acc.SubscriptionUntil, err)
	}

	// Duplicate activation must not extend twice.
	if w := postRuStoreNotify(s, body); w.Code != http.StatusOK {
		t.Fatalf("duplicate activate: status=%d", w.Code)
	}
	acc2, _ := s.accounts.ByToken(a.Token)
	if acc2.SubscriptionUntil != acc.SubscriptionUntil {
		t.Fatalf("duplicate activation changed subscription: %q -> %q", acc.SubscriptionUntil, acc2.SubscriptionUntil)
	}

	// Renewal without developer_payload must recover the owner from the
	// earlier event and extend the subscription by another 30 days.
	renewed := map[string]any{
		"product_code":            "pro_month",
		"event_time":              "2026-01-31T10:00:00.000Z",
		"subscription_event_type": "RENEWED",
		"status_new":              "ACTIVE",
		"period_new":              "MAIN",
		"autorenewing":            true,
		"invoice_id":              "inv-s2",
		"order_id":                "ord-s2",
		"purchase_id":             "sub-pur-1",
	}
	body = ruStoreNotifyBody(t, key, "sub-notif-2", "SUBSCRIPTION_EVENT", 12345, renewed)
	if w := postRuStoreNotify(s, body); w.Code != http.StatusOK {
		t.Fatalf("renewed notify: status=%d body=%s", w.Code, w.Body.String())
	}
	acc3, _ := s.accounts.ByToken(a.Token)
	until3, err := time.Parse(time.RFC3339, acc3.SubscriptionUntil)
	if err != nil {
		t.Fatal(err)
	}
	if diff := until3.Sub(until); diff < 29*24*time.Hour || diff > 31*24*time.Hour {
		t.Fatalf("renewal did not extend by ~30 days: %v -> %v", until, until3)
	}

	// CANCELLED must not grant anything.
	cancelled := map[string]any{
		"product_code":            "pro_month",
		"event_time":              "2026-02-01T10:00:00.000Z",
		"subscription_event_type": "CANCELLED",
		"status_new":              "ACTIVE",
		"autorenewing":            false,
		"purchase_id":             "sub-pur-1",
		"developer_payload":       a.ID,
	}
	body = ruStoreNotifyBody(t, key, "sub-notif-3", "SUBSCRIPTION_EVENT", 12345, cancelled)
	if w := postRuStoreNotify(s, body); w.Code != http.StatusOK {
		t.Fatalf("cancelled notify: status=%d", w.Code)
	}
	acc4, _ := s.accounts.ByToken(a.Token)
	if acc4.SubscriptionUntil != acc3.SubscriptionUntil {
		t.Fatalf("CANCELLED changed subscription: %q -> %q", acc3.SubscriptionUntil, acc4.SubscriptionUntil)
	}
}

func TestRuStoreNotifyValidation(t *testing.T) {
	s, key := newRuStoreTestServer(t)

	// Corrupt payload.
	w := postRuStoreNotify(s, `{"id":"1","timestamp":"t","payload":"not-base64!!"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad payload: status=%d, want 400", w.Code)
	}

	// Encrypted with a different key.
	otherKey := bytes.Repeat([]byte{0x7f}, 32)
	body := ruStoreNotifyBody(t, otherKey, "n", "INVOICE_STATUS", 12345, map[string]any{"purchase_id": "x"})
	if w := postRuStoreNotify(s, body); w.Code != http.StatusBadRequest {
		t.Fatalf("wrong key: status=%d, want 400", w.Code)
	}

	// Wrong app_id.
	body = ruStoreNotifyBody(t, key, "n", "INVOICE_STATUS", 99999, map[string]any{"purchase_id": "x"})
	if w := postRuStoreNotify(s, body); w.Code != http.StatusBadRequest {
		t.Fatalf("wrong app_id: status=%d, want 400", w.Code)
	}

	// Test event always succeeds and grants nothing.
	body = ruStoreNotifyBody(t, key, "n-test", "TEST_EVENT", 12345, map[string]any{"test": "TEST"})
	if w := postRuStoreNotify(s, body); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"test":true`) {
		t.Fatalf("test event: status=%d body=%s", w.Code, w.Body.String())
	}

	// Unknown product is recorded but not granted.
	a, err := s.accounts.Register()
	if err != nil {
		t.Fatal(err)
	}
	body = ruStoreNotifyBody(t, key, "n-unknown", "INVOICE_STATUS", 12345, map[string]any{
		"product_code":      "mystery",
		"status_new":        "CONFIRMED",
		"purchase_id":       "pur-unknown",
		"developer_payload": a.ID,
	})
	if w := postRuStoreNotify(s, body); w.Code != http.StatusOK {
		t.Fatalf("unknown product: status=%d body=%s", w.Code, w.Body.String())
	}
	acc, _ := s.accounts.ByToken(a.Token)
	if acc.Credits != 0 {
		t.Fatalf("unknown product granted credits: %d", acc.Credits)
	}
	rec, ok := s.purchases.Get("invoice:pur-unknown")
	if !ok || rec.Applied || rec.ProductCode != "mystery" {
		t.Fatalf("unknown product record: %+v", rec)
	}

	// Missing key disables the endpoint.
	s.cfg.RuStoreKey = ""
	if w := postRuStoreNotify(s, body); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing key: status=%d, want 503", w.Code)
	}
}

func TestRuStoreSandboxKey(t *testing.T) {
	s, _ := newRuStoreTestServer(t)
	sandboxKey := bytes.Repeat([]byte{0x5c}, 32)
	s.cfg.RuStoreSandboxKey = base64.StdEncoding.EncodeToString(sandboxKey)
	a, err := s.accounts.Register()
	if err != nil {
		t.Fatal(err)
	}
	data := map[string]any{
		"product_code":      "pack10",
		"status_new":        "CONFIRMED",
		"purchase_id":       "pur-sandbox",
		"developer_payload": a.ID,
	}
	body := ruStoreNotifyBody(t, sandboxKey, "n-sandbox", "INVOICE_STATUS_SANDBOX", 12345, data)
	if w := postRuStoreNotify(s, body); w.Code != http.StatusOK {
		t.Fatalf("sandbox notify: status=%d body=%s", w.Code, w.Body.String())
	}
	acc, _ := s.accounts.ByToken(a.Token)
	if acc.Credits != 10 {
		t.Fatalf("sandbox notify credits: got %d, want 10", acc.Credits)
	}
	rec, ok := s.purchases.Get("invoice:pur-sandbox")
	if !ok || rec.Environment != "sandbox" || !rec.Applied {
		t.Fatalf("sandbox purchase record: %+v", rec)
	}

	// A server without the sandbox key must reject sandbox-encrypted payloads.
	s2, _ := newRuStoreTestServer(t)
	body = ruStoreNotifyBody(t, sandboxKey, "n-sandbox", "INVOICE_STATUS_SANDBOX", 12345, data)
	if w := postRuStoreNotify(s2, body); w.Code != http.StatusBadRequest {
		t.Fatalf("sandbox without key: status=%d, want 400", w.Code)
	}
}

func TestRuStoreSubscriptionTolerantData(t *testing.T) {
	s, key := newRuStoreTestServer(t)
	a, err := s.accounts.Register()
	if err != nil {
		t.Fatal(err)
	}
	// Numeric ids and string boolean, as RuStore actually sends in some events.
	data := map[string]any{
		"product_code":            "pro_month",
		"event_time":              "2026-12-21T20:09:34.000Z",
		"subscription_event_type": "ACTIVATED",
		"status_new":              "ACTIVE",
		"period_new":              "MAIN",
		"autorenewing":            "true",
		"invoice_id":              10000337640,
		"order_id":                12345,
		"purchase_id":             "sub-numeric-1",
		"developer_payload":       a.ID,
	}
	body := ruStoreNotifyBody(t, key, "sub-numeric", "SUBSCRIPTION_EVENT_SANDBOX", 12345, data)
	if w := postRuStoreNotify(s, body); w.Code != http.StatusOK {
		t.Fatalf("tolerant sub notify: status=%d body=%s", w.Code, w.Body.String())
	}
	acc, _ := s.accounts.ByToken(a.Token)
	if acc.SubscriptionUntil == "" {
		t.Fatal("subscription not activated from numeric-id event")
	}
	rec, ok := s.purchases.Get("sub:sub-numeric-1:ACTIVATED:10000337640")
	if !ok || !rec.Applied || rec.Environment != "sandbox" {
		t.Fatalf("bad subscription purchase record: %+v (ok=%v)", rec, ok)
	}
}

func TestDecodeRuStoreDataDoubleEncoded(t *testing.T) {
	inner := `{"purchase_id":"p1","status_new":"CONFIRMED","invoice_id":42}`
	quoted, _ := json.Marshal(inner)
	m, err := decodeRuStoreData(string(quoted))
	if err != nil {
		t.Fatal(err)
	}
	if jsonFieldString(m, "purchase_id") != "p1" || jsonFieldString(m, "invoice_id") != "42" {
		t.Fatalf("unexpected decoded map: %v", m)
	}
}

func TestParseDeveloperPayload(t *testing.T) {
	cases := map[string]string{
		"":                      "",
		"acc-1":                 "acc-1",
		" account:acc-2 ":       "acc-2",
		`{"accountId":"acc-3"}`: "acc-3",
		`{"accountId": ""}`:     "",
		`{"accountId":`:         "",
	}
	for in, want := range cases {
		if got := parseDeveloperPayload(in); got != want {
			t.Fatalf("parseDeveloperPayload(%q) = %q, want %q", in, got, want)
		}
	}
}
