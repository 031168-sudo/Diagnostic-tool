package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPurchaseStorePersistsAndMerges(t *testing.T) {
	dir := t.TempDir()
	st := NewPurchaseStore(dir)
	p := Purchase{
		Key:            "purchase-1",
		PurchaseID:     "purchase-1",
		AccountID:      "acc-1",
		ProductCode:    "pack10",
		Kind:           "invoice",
		Status:         "PAID",
		InvoiceID:      "inv-1",
		NotificationID: "notif-1",
	}
	saved, err := st.Upsert(p)
	if err != nil {
		t.Fatal(err)
	}
	if saved.CreatedAt == "" || saved.UpdatedAt == "" {
		t.Fatalf("timestamps not set: %+v", saved)
	}

	// Update only status: existing fields must survive.
	updated, err := st.Upsert(Purchase{Key: p.Key, Status: "CONFIRMED", NotificationID: "notif-2"})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status != "CONFIRMED" || updated.ProductCode != "pack10" || updated.AccountID != "acc-1" || updated.InvoiceID != "inv-1" {
		t.Fatalf("merge failed: %+v", updated)
	}

	// Reload from disk.
	st2 := NewPurchaseStore(dir)
	got, ok := st2.Get(p.Key)
	if !ok || got.Status != "CONFIRMED" || got.ProductCode != "pack10" || got.AccountID != "acc-1" {
		t.Fatalf("reload failed: ok=%v purchase=%+v", ok, got)
	}
	if len(st2.List()) != 1 {
		t.Fatalf("list size: got %d, want 1", len(st2.List()))
	}
	if _, ok := st2.Get("missing"); ok {
		t.Fatal("missing purchase must not exist")
	}

	// The file must not be world-readable.
	info, err := os.Stat(filepath.Join(dir, "purchases.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("purchases.json permissions: got %o, want 600", info.Mode().Perm())
	}
}

func TestApplyPurchaseIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	s := &Server{
		accounts:  NewAccountStore(dir, defaultFreeDiagnostics),
		purchases: NewPurchaseStore(dir),
	}
	a, err := s.accounts.Register()
	if err != nil {
		t.Fatal(err)
	}
	p := Purchase{
		Key:         "purchase-42",
		PurchaseID:  "purchase-42",
		AccountID:   a.ID,
		ProductCode: "pack10",
		Kind:        "invoice",
		Status:      "CONFIRMED",
	}

	applied, err := s.ApplyPurchase(p, 10, 0)
	if err != nil || !applied {
		t.Fatalf("first apply: applied=%v err=%v", applied, err)
	}
	// Duplicate notification for the same purchase must not grant again.
	applied, err = s.ApplyPurchase(p, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if applied {
		t.Fatal("duplicate purchase was applied twice")
	}
	// Even a differently-built purchase with the same key is a duplicate.
	applied, err = s.ApplyPurchase(Purchase{Key: p.Key, AccountID: a.ID, ProductCode: "pack10"}, 10, 5)
	if err != nil {
		t.Fatal(err)
	}
	if applied {
		t.Fatal("same-key purchase was applied twice")
	}

	got, err := s.accounts.ByToken(a.Token)
	if err != nil {
		t.Fatal(err)
	}
	if got.Credits != 10 {
		t.Fatalf("credits after duplicate: got %d, want 10", got.Credits)
	}
	if got.SubscriptionUntil != "" {
		t.Fatalf("duplicate must not extend subscription: %q", got.SubscriptionUntil)
	}
	rec, ok := s.purchases.Get(p.Key)
	if !ok || !rec.Applied || rec.AppliedAt == "" || rec.Credits != 10 {
		t.Fatalf("purchase record not marked applied: %+v", rec)
	}

	// Reload: the idempotency marker must persist.
	s2 := &Server{
		accounts:  NewAccountStore(dir, defaultFreeDiagnostics),
		purchases: NewPurchaseStore(dir),
	}
	applied, err = s2.ApplyPurchase(p, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if applied {
		t.Fatal("purchase applied again after reload")
	}
	got2, err := s2.accounts.ByToken(a.Token)
	if err != nil {
		t.Fatal(err)
	}
	if got2.Credits != 10 {
		t.Fatalf("credits after reload duplicate: got %d, want 10", got2.Credits)
	}
}

func TestGrantOncePersistsSubscriptionAndKey(t *testing.T) {
	dir := t.TempDir()
	st := NewAccountStore(dir, defaultFreeDiagnostics)
	a, err := st.Register()
	if err != nil {
		t.Fatal(err)
	}
	applied, acc, err := st.GrantOnce(a.ID, "sub-1", 0, 30)
	if err != nil || !applied || acc.SubscriptionUntil == "" {
		t.Fatalf("grant once: applied=%v acc=%+v err=%v", applied, acc, err)
	}
	until, err := time.Parse(time.RFC3339, acc.SubscriptionUntil)
	if err != nil || until.Before(time.Now().Add(29*24*time.Hour)) {
		t.Fatalf("bad subscription until: %v (%v)", until, err)
	}
	applied, _, err = st.GrantOnce(a.ID, "sub-1", 5, 30)
	if err != nil || applied {
		t.Fatalf("duplicate grant once: applied=%v err=%v", applied, err)
	}

	// The key and the granted period must survive a restart.
	st2 := NewAccountStore(dir, defaultFreeDiagnostics)
	applied, acc2, err := st2.GrantOnce(a.ID, "sub-1", 5, 30)
	if err != nil || applied {
		t.Fatalf("duplicate grant once after reload: applied=%v err=%v", applied, err)
	}
	if acc2.Credits != 0 || acc2.SubscriptionUntil != acc.SubscriptionUntil {
		t.Fatalf("state changed after reload duplicate: %+v", acc2)
	}

	// Sanity: the persisted accounts file contains the applied key.
	b, err := os.ReadFile(filepath.Join(dir, "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Accounts []Account `json:"accounts"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	if len(raw.Accounts) != 1 || raw.Accounts[0].AppliedPurchases["sub-1"] == "" {
		t.Fatalf("applied key not persisted: %s", b)
	}
}
