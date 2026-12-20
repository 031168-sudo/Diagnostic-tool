package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Purchase is one recorded RuStore purchase/event. Key is the idempotency key
// used to grant entitlements exactly once.
type Purchase struct {
	Key            string `json:"key"`
	PurchaseID     string `json:"purchaseId"`
	AccountID      string `json:"accountId,omitempty"`
	ProductCode    string `json:"productCode"`
	Kind           string `json:"kind"`
	Status         string `json:"status"`
	EventType      string `json:"eventType,omitempty"`
	InvoiceID      string `json:"invoiceId,omitempty"`
	OrderID        string `json:"orderId,omitempty"`
	PurchaseToken  string `json:"purchaseToken,omitempty"`
	NotificationID string `json:"notificationId,omitempty"`
	Environment    string `json:"environment,omitempty"`
	Credits        int    `json:"credits,omitempty"`
	SubDays        int    `json:"subDays,omitempty"`
	Applied        bool   `json:"applied"`
	AppliedAt      string `json:"appliedAt,omitempty"`
	CreatedAt      string `json:"createdAt"`
	UpdatedAt      string `json:"updatedAt"`
}

type purchasesFile struct {
	Purchases []*Purchase `json:"purchases"`
}

// PurchaseStore persists purchases in DATA_DIR/purchases.json.
type PurchaseStore struct {
	path  string
	mu    sync.Mutex
	byKey map[string]*Purchase
}

func NewPurchaseStore(root string) *PurchaseStore {
	s := &PurchaseStore{
		path:  filepath.Join(root, "purchases.json"),
		byKey: map[string]*Purchase{},
	}
	s.load()
	return s
}

func (s *PurchaseStore) load() {
	b, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var f purchasesFile
	if json.Unmarshal(b, &f) != nil {
		return
	}
	for _, p := range f.Purchases {
		if p == nil || p.Key == "" {
			continue
		}
		s.byKey[p.Key] = p
	}
}

func (s *PurchaseStore) saveLocked() error {
	f := purchasesFile{Purchases: make([]*Purchase, 0, len(s.byKey))}
	for _, p := range s.byKey {
		f.Purchases = append(f.Purchases, p)
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// Get returns a copy of the purchase for key.
func (s *PurchaseStore) Get(key string) (Purchase, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.byKey[key]
	if !ok {
		return Purchase{}, false
	}
	return *p, true
}

// Upsert records or updates a purchase. On update, non-empty fields from p
// override stored ones; Applied/AppliedAt are only ever set to true.
func (s *PurchaseStore) Upsert(p Purchase) (Purchase, error) {
	if p.Key == "" {
		return Purchase{}, errors.New("пустой ключ покупки")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.byKey[p.Key]; ok {
		merged := *existing
		if p.PurchaseID != "" {
			merged.PurchaseID = p.PurchaseID
		}
		if p.AccountID != "" {
			merged.AccountID = p.AccountID
		}
		if p.ProductCode != "" {
			merged.ProductCode = p.ProductCode
		}
		if p.Kind != "" {
			merged.Kind = p.Kind
		}
		if p.Status != "" {
			merged.Status = p.Status
		}
		if p.EventType != "" {
			merged.EventType = p.EventType
		}
		if p.InvoiceID != "" {
			merged.InvoiceID = p.InvoiceID
		}
		if p.OrderID != "" {
			merged.OrderID = p.OrderID
		}
		if p.PurchaseToken != "" {
			merged.PurchaseToken = p.PurchaseToken
		}
		if p.NotificationID != "" {
			merged.NotificationID = p.NotificationID
		}
		if p.Environment != "" {
			merged.Environment = p.Environment
		}
		if p.Credits > 0 {
			merged.Credits = p.Credits
		}
		if p.SubDays > 0 {
			merged.SubDays = p.SubDays
		}
		if p.Applied {
			merged.Applied = true
			if p.AppliedAt != "" {
				merged.AppliedAt = p.AppliedAt
			}
		}
		merged.UpdatedAt = now()
		s.byKey[p.Key] = &merged
		if err := s.saveLocked(); err != nil {
			return Purchase{}, err
		}
		return merged, nil
	}
	if p.CreatedAt == "" {
		p.CreatedAt = now()
	}
	p.UpdatedAt = now()
	cp := p
	s.byKey[p.Key] = &cp
	if err := s.saveLocked(); err != nil {
		return Purchase{}, err
	}
	return cp, nil
}

// FindByAccountPurchase returns a stored purchase with the given RuStore
// purchase_id that already has an owner. It lets later subscription events
// (renewals without developer_payload) reuse the owner from the first event.
func (s *PurchaseStore) FindByAccountPurchase(purchaseID string) (Purchase, bool) {
	purchaseID = strings.TrimSpace(purchaseID)
	if purchaseID == "" {
		return Purchase{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.byKey {
		if p.PurchaseID == purchaseID && p.AccountID != "" {
			return *p, true
		}
	}
	return Purchase{}, false
}

// List returns all purchases, newest first.
func (s *PurchaseStore) List() []Purchase {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Purchase, 0, len(s.byKey))
	for _, p := range s.byKey {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// ApplyPurchase records p and, if its key was not applied before, grants the
// purchase's credits/subscription to p.AccountID exactly once. The account
// store keeps its own copy of applied keys, so even a crash between granting
// and saving the purchase cannot cause a double grant.
func (s *Server) ApplyPurchase(p Purchase, credits, subDays int) (bool, error) {
	if s.purchases == nil || s.accounts == nil {
		return false, errors.New("покупки не настроены на сервере")
	}
	if p.Key == "" {
		return false, errors.New("пустой ключ покупки")
	}
	if existing, ok := s.purchases.Get(p.Key); ok && existing.Applied {
		return false, nil
	}
	if p.AccountID == "" {
		return false, errors.New("покупка не привязана к аккаунту")
	}
	granted, _, err := s.accounts.GrantOnce(p.AccountID, p.Key, credits, subDays)
	if err != nil {
		return false, err
	}
	p.Credits = credits
	p.SubDays = subDays
	p.Applied = true
	p.AppliedAt = now()
	if _, err := s.purchases.Upsert(p); err != nil {
		return granted, err
	}
	return granted, nil
}
