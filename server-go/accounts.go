package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

var errAccountNotFound = errors.New("аккаунт не найден")
var errBadTransferCode = errors.New("неверный или истёкший код переноса")
var errNoDiagnostics = errors.New("бесплатные диагностики закончились")

const transferCodeTTL = 20 * time.Minute
const defaultFreeDiagnostics = 2

const transferAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

type Account struct {
	ID                string            `json:"id"`
	Token             string            `json:"token"`
	Credits           int               `json:"credits"`
	FreeUsed          int               `json:"freeUsed,omitempty"`
	SubscriptionUntil string            `json:"subscriptionUntil,omitempty"`
	AppliedPurchases  map[string]string `json:"appliedPurchases,omitempty"`
	CreatedAt         string            `json:"createdAt"`
}

type accountsFile struct {
	Accounts []*Account `json:"accounts"`
}

// AdminClient is a safe snapshot: authentication tokens must never be listed.
type AdminClient struct {
	AccountID         string `json:"accountId"`
	CreatedAt         string `json:"createdAt"`
	Credits           int    `json:"credits"`
	SubscriptionUntil string `json:"subscriptionUntil"`
}

func (s *AccountStore) Clients() []AdminClient {
	s.mu.Lock()
	defer s.mu.Unlock()
	clients := make([]AdminClient, 0, len(s.byID))
	for _, a := range s.byID {
		clients = append(clients, AdminClient{a.ID, a.CreatedAt, a.Credits, a.SubscriptionUntil})
	}
	sort.Slice(clients, func(i, j int) bool { return clients[i].AccountID < clients[j].AccountID })
	return clients
}

type transferCode struct {
	AccountID string
	ExpiresAt time.Time
}

type AccountStore struct {
	path      string
	freeLimit int
	mu        sync.Mutex
	byID      map[string]*Account
	byToken   map[string]*Account
	transfers map[string]*transferCode
}

func NewAccountStore(root string, freeLimit int) *AccountStore {
	if freeLimit < 0 {
		freeLimit = defaultFreeDiagnostics
	}
	s := &AccountStore{
		path:      filepath.Join(root, "accounts.json"),
		freeLimit: freeLimit,
		byID:      map[string]*Account{},
		byToken:   map[string]*Account{},
		transfers: map[string]*transferCode{},
	}
	s.load()
	return s
}

func (s *AccountStore) load() {
	b, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var f accountsFile
	if json.Unmarshal(b, &f) != nil {
		return
	}
	for _, a := range f.Accounts {
		if a == nil || a.ID == "" || a.Token == "" {
			continue
		}
		s.byID[a.ID] = a
		s.byToken[a.Token] = a
	}
}

func (s *AccountStore) saveLocked() error {
	f := accountsFile{Accounts: make([]*Account, 0, len(s.byID))}
	for _, a := range s.byID {
		f.Accounts = append(f.Accounts, a)
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *AccountStore) Register() (*Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := &Account{ID: newID(), Token: newSecret(32), CreatedAt: now()}
	s.byID[a.ID] = a
	s.byToken[a.Token] = a
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return a, nil
}

func (s *AccountStore) ByToken(token string) (*Account, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, errAccountNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if a, ok := s.byToken[token]; ok {
		return a, nil
	}
	return nil, errAccountNotFound
}

func (s *AccountStore) ByID(accountID string) (*Account, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return nil, errAccountNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if a, ok := s.byID[accountID]; ok {
		return a, nil
	}
	return nil, errAccountNotFound
}

func (s *AccountStore) CreateTransfer(accountID string) (string, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.byID[accountID]; !ok {
		return "", time.Time{}, errAccountNotFound
	}
	exp := time.Now().Add(transferCodeTTL)
	code := s.uniqueCodeLocked()
	s.transfers[code] = &transferCode{AccountID: accountID, ExpiresAt: exp}
	return code, exp, nil
}

func (s *AccountStore) uniqueCodeLocked() string {
	for {
		code := newTransferCode()
		if _, exists := s.transfers[code]; !exists {
			return code
		}
	}
}

func (s *AccountStore) RedeemTransfer(code string) (*Account, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	s.mu.Lock()
	defer s.mu.Unlock()
	tc, ok := s.transfers[code]
	if !ok || time.Now().After(tc.ExpiresAt) {
		delete(s.transfers, code)
		return nil, errBadTransferCode
	}
	delete(s.transfers, code)
	a, ok := s.byID[tc.AccountID]
	if !ok {
		return nil, errAccountNotFound
	}
	return a, nil
}

func (s *AccountStore) AddCredits(accountID string, n int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.byID[accountID]
	if !ok {
		return errAccountNotFound
	}
	a.Credits += n
	return s.saveLocked()
}

func (s *AccountStore) GrantSubscription(accountID string, until time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.byID[accountID]
	if !ok {
		return errAccountNotFound
	}
	a.SubscriptionUntil = until.UTC().Format(time.RFC3339)
	return s.saveLocked()
}

// Grant atomically adds credits and/or extends the subscription. An active
// subscription is extended from its current end date, otherwise one starts
// now. Returns a snapshot of the updated account.
func (s *AccountStore) Grant(accountID string, credits, subDays int) (*Account, time.Time, error) {
	if credits < 0 || subDays < 0 {
		return nil, time.Time{}, errors.New("отрицательные значения не допускаются")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.byID[accountID]
	if !ok {
		return nil, time.Time{}, errAccountNotFound
	}
	if credits > 0 {
		a.Credits += credits
	}
	var until time.Time
	if subDays > 0 {
		base := time.Now()
		if t, err := time.Parse(time.RFC3339, a.SubscriptionUntil); err == nil && t.After(base) {
			base = t
		}
		until = base.Add(time.Duration(subDays) * 24 * time.Hour)
		a.SubscriptionUntil = until.UTC().Format(time.RFC3339)
	}
	if err := s.saveLocked(); err != nil {
		return nil, time.Time{}, err
	}
	snap := *a
	return &snap, until, nil
}

// GrantOnce grants credits/subscription for an idempotency key at most once
// per account. A repeated key returns applied=false and changes nothing.
func (s *AccountStore) GrantOnce(accountID, key string, credits, subDays int) (bool, *Account, error) {
	if strings.TrimSpace(key) == "" {
		return false, nil, errors.New("пустой ключ идемпотентности")
	}
	if credits < 0 || subDays < 0 {
		return false, nil, errors.New("отрицательные значения не допускаются")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.byID[accountID]
	if !ok {
		return false, nil, errAccountNotFound
	}
	if _, done := a.AppliedPurchases[key]; done {
		snap := *a
		return false, &snap, nil
	}
	if a.AppliedPurchases == nil {
		a.AppliedPurchases = map[string]string{}
	}
	if credits > 0 {
		a.Credits += credits
	}
	if subDays > 0 {
		base := time.Now()
		if t, err := time.Parse(time.RFC3339, a.SubscriptionUntil); err == nil && t.After(base) {
			base = t
		}
		until := base.Add(time.Duration(subDays) * 24 * time.Hour)
		a.SubscriptionUntil = until.UTC().Format(time.RFC3339)
	}
	a.AppliedPurchases[key] = now()
	if err := s.saveLocked(); err != nil {
		return false, nil, err
	}
	snap := *a
	return true, &snap, nil
}

func subscriptionActive(a *Account, now time.Time) bool {
	if a.SubscriptionUntil == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339, a.SubscriptionUntil)
	if err != nil {
		return false
	}
	return now.Before(t)
}

// Spend pays for one diagnostic attempt: active subscription, then the
// lifetime free quota, then paid credits. Returns errNoDiagnostics when the
// account has no way to pay.
func (s *AccountStore) Spend(accountID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.byID[accountID]
	if !ok {
		return errAccountNotFound
	}
	if subscriptionActive(a, time.Now()) {
		return nil
	}
	if a.FreeUsed < s.freeLimit {
		a.FreeUsed++
		return s.saveLocked()
	}
	if a.Credits > 0 {
		a.Credits--
		return s.saveLocked()
	}
	return errNoDiagnostics
}

// FreeLeft returns how many free diagnostics remain (0 if subscription active
// or quota exhausted).
func (s *AccountStore) FreeLeft(accountID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.byID[accountID]
	if !ok {
		return 0
	}
	if subscriptionActive(a, time.Now()) {
		return 0
	}
	left := s.freeLimit - a.FreeUsed
	if left < 0 {
		return 0
	}
	return left
}

func newSecret(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func newTransferCode() string {
	var sb strings.Builder
	max := big.NewInt(int64(len(transferAlphabet)))
	for i := 0; i < 8; i++ {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			panic(err)
		}
		sb.WriteByte(transferAlphabet[n.Int64()])
	}
	return sb.String()
}

type publicAccount struct {
	AccountID         string `json:"accountId"`
	Token             string `json:"token,omitempty"`
	Credits           int    `json:"credits"`
	FreeUsed          int    `json:"freeUsed"`
	FreeLeft          int    `json:"freeLeft"`
	FreeLimit         int    `json:"freeLimit"`
	SubscriptionUntil string `json:"subscriptionUntil,omitempty"`
	SpentMicros       int64  `json:"spentMicros"`
}

func (s *Server) publicAccountOf(a *Account, withToken bool) publicAccount {
	freeLeft := s.accounts.freeLimit - a.FreeUsed
	if freeLeft < 0 || subscriptionActive(a, time.Now()) {
		freeLeft = 0
	}
	pa := publicAccount{
		AccountID:         a.ID,
		Credits:           a.Credits,
		FreeUsed:          a.FreeUsed,
		FreeLeft:          freeLeft,
		FreeLimit:         s.accounts.freeLimit,
		SubscriptionUntil: a.SubscriptionUntil,
	}
	if withToken {
		pa.Token = a.Token
	}
	if s.usage != nil {
		pa.SpentMicros = s.usage.Totals(a.ID).CostMicros
	}
	return pa
}

// requireDiagnosticQuota checks that the request belongs to a known account
// with an available diagnostic, and spends it. On failure it writes the HTTP
// error response and returns ok=false.
func (s *Server) requireDiagnosticQuota(w http.ResponseWriter, r *http.Request) (string, bool) {
	a, ok := s.accountFromRequest(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "Нужен аккаунт: зарегистрируйте его и передайте X-Account-Token",
			"code":  "account_required",
		})
		return "", false
	}
	if err := s.accounts.Spend(a.ID); err != nil {
		if errors.Is(err, errNoDiagnostics) {
			writeJSON(w, http.StatusPaymentRequired, map[string]string{
				"error": "Бесплатные диагностики закончились. Оформите подписку или пакет диагностик.",
				"code":  "limit",
			})
			return "", false
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return "", false
	}
	return a.ID, true
}

func (s *Server) accountFromRequest(r *http.Request) (*Account, bool) {
	token := r.Header.Get("X-Account-Token")
	if token == "" {
		token = r.URL.Query().Get("accountToken")
	}
	a, err := s.accounts.ByToken(token)
	if err != nil {
		return nil, false
	}
	return a, true
}

func (s *Server) handleAccountRegister(w http.ResponseWriter, _ *http.Request) {
	a, err := s.accounts.Register()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, s.publicAccountOf(a, true))
}

func (s *Server) handleAccountMe(w http.ResponseWriter, r *http.Request) {
	a, ok := s.accountFromRequest(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Неизвестный аккаунт"})
		return
	}
	writeJSON(w, http.StatusOK, s.publicAccountOf(a, false))
}

func (s *Server) handleAccountTransferCreate(w http.ResponseWriter, r *http.Request) {
	a, ok := s.accountFromRequest(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Неизвестный аккаунт"})
		return
	}
	code, exp, err := s.accounts.CreateTransfer(a.ID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"code": code, "expiresAt": exp.UTC().Format(time.RFC3339)})
}

func (s *Server) handleAccountTransferRedeem(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Code string `json:"code"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body)
	a, err := s.accounts.RedeemTransfer(body.Code)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, s.publicAccountOf(a, true))
}
