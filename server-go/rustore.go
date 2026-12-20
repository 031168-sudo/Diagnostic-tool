package main

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
)

// RuStore Pay server notifications.
// Docs: https://www.rustore.ru/help/developers/monetization/payment-callback/notification
// The outer body is {id, timestamp, payload}; payload is Base64(IV || AES-256-GCM
// ciphertext || tag), IV=12, tag=16.

type ruStoreEnvelope struct {
	ID        string `json:"id"`
	Timestamp string `json:"timestamp"`
	Payload   string `json:"payload"`
}

type ruStoreEvent struct {
	NotificationType string          `json:"notification_type"`
	AppID            json.RawMessage `json:"app_id"`
	Data             string          `json:"data"`
}

type ruStoreInvoiceData struct {
	ProductCode      string `json:"product_code"`
	ChangeStatusTime string `json:"change_status_time"`
	StatusNew        string `json:"status_new"`
	StatusOld        string `json:"status_old"`
	PurchaseToken    string `json:"purchase_token"`
	InvoiceID        string `json:"invoice_id"`
	OrderID          string `json:"order_id"`
	PurchaseID       string `json:"purchase_id"`
	DeveloperPayload string `json:"developer_payload"`
}

type ruStoreSubscriptionData struct {
	ProductCode           string `json:"product_code"`
	EventTime             string `json:"event_time"`
	SubscriptionEventType string `json:"subscription_event_type"`
	StatusNew             string `json:"status_new"`
	StatusOld             string `json:"status_old"`
	PeriodOld             string `json:"period_old"`
	PeriodNew             string `json:"period_new"`
	Autorenewing          bool   `json:"autorenewing"`
	InvoiceID             string `json:"invoice_id"`
	OrderID               string `json:"order_id"`
	PurchaseID            string `json:"purchase_id"`
	DeveloperPayload      string `json:"developer_payload"`
}

func decryptRuStorePayload(encoded, keyB64 string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(keyB64))
	if err != nil {
		return nil, errors.New("RUSTORE_KEY не является корректным Base64")
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("RUSTORE_KEY: нужно 32 байта (AES-256), получено %d", len(key))
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return nil, errors.New("payload не является корректным Base64")
	}
	const ivLen = 12
	const tagLen = 16
	if len(decoded) <= ivLen+tagLen {
		return nil, errors.New("payload слишком короткий")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, decoded[:ivLen], decoded[ivLen:], nil)
	if err != nil {
		return nil, errors.New("не удалось расшифровать payload (неверный ключ или повреждённые данные)")
	}
	return plain, nil
}

// decryptRuStoreWithKeys tries the production key first, then the separate
// sandbox key (RuStore generates a different key for test notifications).
func decryptRuStoreWithKeys(encoded, prodKey, sandboxKey string) ([]byte, string, error) {
	var firstErr error
	if prodKey != "" {
		plain, err := decryptRuStorePayload(encoded, prodKey)
		if err == nil {
			return plain, "prod", nil
		}
		firstErr = err
	}
	if sandboxKey != "" {
		plain, err := decryptRuStorePayload(encoded, sandboxKey)
		if err == nil {
			return plain, "sandbox", nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr == nil {
		firstErr = errors.New("RUSTORE_KEY не настроен")
	}
	return nil, "", firstErr
}

func rawJSONValue(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var v string
		if json.Unmarshal(raw, &v) == nil {
			return v
		}
	}
	return s
}

// parseDeveloperPayload extracts the account id passed by the app when buying.
// Accepts a plain id, "account:<id>", or a JSON object {"accountId":"..."}.
func parseDeveloperPayload(payload string) string {
	payload = strings.TrimSpace(payload)
	if payload == "" {
		return ""
	}
	if strings.HasPrefix(payload, "{") {
		var v struct {
			AccountID string `json:"accountId"`
		}
		if json.Unmarshal([]byte(payload), &v) == nil {
			return strings.TrimSpace(v.AccountID)
		}
		return ""
	}
	if strings.HasPrefix(payload, "account:") {
		return strings.TrimSpace(strings.TrimPrefix(payload, "account:"))
	}
	return payload
}

func (s *Server) ruStoreGrant(productCode string) (credits, subDays int, known bool) {
	code := strings.TrimSpace(productCode)
	if code == "" {
		return 0, 0, false
	}
	if code == s.cfg.RuStorePackProduct && s.cfg.RuStorePackCredits > 0 {
		return s.cfg.RuStorePackCredits, 0, true
	}
	if code == s.cfg.RuStoreProProduct && s.cfg.RuStoreProDays > 0 {
		return 0, s.cfg.RuStoreProDays, true
	}
	return 0, 0, false
}

func (s *Server) handleRuStoreNotify(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	prodKey := strings.TrimSpace(s.cfg.RuStoreKey)
	sandboxKey := strings.TrimSpace(s.cfg.RuStoreSandboxKey)
	if prodKey == "" && sandboxKey == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "RUSTORE_KEY не настроен"})
		return
	}
	if s.purchases == nil || s.accounts == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Покупки не настроены на сервере"})
		return
	}
	var env ruStoreEnvelope
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&env); err != nil || strings.TrimSpace(env.Payload) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Некорректное уведомление"})
		return
	}
	plain, keyKind, err := decryptRuStoreWithKeys(env.Payload, prodKey, sandboxKey)
	if err != nil {
		log.Printf("rustore: отклонено уведомление id=%s: %v", env.ID, err)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var ev ruStoreEvent
	if err := json.Unmarshal(plain, &ev); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Некорректный payload"})
		return
	}
	if s.cfg.RuStoreAppID != "" && rawJSONValue(ev.AppID) != s.cfg.RuStoreAppID {
		log.Printf("rustore: уведомление id=%s с чужим app_id=%s", env.ID, rawJSONValue(ev.AppID))
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Чужой app_id"})
		return
	}

	nt := strings.ToUpper(strings.TrimSpace(ev.NotificationType))
	envLabel := "prod"
	if strings.HasSuffix(nt, "_SANDBOX") {
		envLabel = "sandbox"
	}
	if keyKind == "sandbox" && envLabel != "sandbox" {
		log.Printf("rustore: уведомление id=%s расшифровано тестовым ключом, но тип %q не *_SANDBOX", env.ID, nt)
	} else if keyKind == "prod" && envLabel == "sandbox" {
		log.Printf("rustore: уведомление id=%s типа %q расшифровано рабочим ключом", env.ID, nt)
	}
	var status int
	switch nt {
	case "TEST_EVENT", "TEST_EVENT_SANDBOX":
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "test": true})
		return
	case "INVOICE_STATUS", "INVOICE_STATUS_SANDBOX":
		status, err = s.handleRuStoreInvoice(env, ev, envLabel)
	case "SUBSCRIPTION_EVENT", "SUBSCRIPTION_EVENT_SANDBOX":
		status, err = s.handleRuStoreSubscription(env, ev, envLabel)
	default:
		log.Printf("rustore: неизвестный тип уведомления %q", ev.NotificationType)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	if err != nil {
		log.Printf("rustore: ошибка обработки %s: %v", nt, err)
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleRuStoreInvoice(env ruStoreEnvelope, ev ruStoreEvent, envLabel string) (int, error) {
	var d ruStoreInvoiceData
	if err := json.Unmarshal([]byte(ev.Data), &d); err != nil {
		return http.StatusBadRequest, errors.New("некорректные данные платежа")
	}
	purchaseID := strings.TrimSpace(d.PurchaseID)
	if purchaseID == "" {
		return http.StatusBadRequest, errors.New("нет purchase_id")
	}
	status := strings.ToUpper(strings.TrimSpace(d.StatusNew))
	accountID := parseDeveloperPayload(d.DeveloperPayload)
	p := Purchase{
		Key:            "invoice:" + purchaseID,
		PurchaseID:     purchaseID,
		AccountID:      accountID,
		ProductCode:    d.ProductCode,
		Kind:           "invoice",
		Status:         status,
		InvoiceID:      d.InvoiceID,
		OrderID:        d.OrderID,
		PurchaseToken:  d.PurchaseToken,
		NotificationID: env.ID,
		Environment:    envLabel,
	}
	if _, err := s.purchases.Upsert(p); err != nil {
		return http.StatusInternalServerError, err
	}
	// Consistent grants only on the final successful payment status.
	if status != "CONFIRMED" {
		log.Printf("rustore: invoice %s status=%s (без начисления)", purchaseID, status)
		return http.StatusOK, nil
	}
	credits, _, known := s.ruStoreGrant(d.ProductCode)
	if !known || credits <= 0 {
		log.Printf("rustore: invoice %s неизвестный продукт %q", purchaseID, d.ProductCode)
		return http.StatusOK, nil
	}
	if accountID == "" {
		log.Printf("rustore: invoice %s без developer_payload", purchaseID)
		return http.StatusOK, nil
	}
	if _, err := s.accounts.ByID(accountID); err != nil {
		log.Printf("rustore: invoice %s неизвестный аккаунт %s", purchaseID, accountID)
		return http.StatusOK, nil
	}
	applied, err := s.ApplyPurchase(p, credits, 0)
	if err != nil {
		return http.StatusInternalServerError, err
	}
	log.Printf("rustore: invoice %s %s account=%s applied=%v credits=%d", purchaseID, status, accountID, applied, credits)
	return http.StatusOK, nil
}

func (s *Server) handleRuStoreSubscription(env ruStoreEnvelope, ev ruStoreEvent, envLabel string) (int, error) {
	var d ruStoreSubscriptionData
	if err := json.Unmarshal([]byte(ev.Data), &d); err != nil {
		return http.StatusBadRequest, errors.New("некорректные данные подписки")
	}
	purchaseID := strings.TrimSpace(d.PurchaseID)
	if purchaseID == "" {
		return http.StatusBadRequest, errors.New("нет purchase_id")
	}
	eventType := strings.ToUpper(strings.TrimSpace(d.SubscriptionEventType))
	idPart := strings.TrimSpace(d.InvoiceID)
	if idPart == "" {
		idPart = strings.TrimSpace(d.EventTime)
	}
	if idPart == "" {
		idPart = strings.TrimSpace(env.ID)
	}
	accountID := parseDeveloperPayload(d.DeveloperPayload)
	if accountID == "" {
		if prev, ok := s.purchases.FindByAccountPurchase(purchaseID); ok {
			accountID = prev.AccountID
		}
	}
	p := Purchase{
		Key:            "sub:" + purchaseID + ":" + eventType + ":" + idPart,
		PurchaseID:     purchaseID,
		AccountID:      accountID,
		ProductCode:    d.ProductCode,
		Kind:           "subscription",
		Status:         strings.ToUpper(strings.TrimSpace(d.StatusNew)),
		EventType:      eventType,
		InvoiceID:      d.InvoiceID,
		OrderID:        d.OrderID,
		NotificationID: env.ID,
		Environment:    envLabel,
	}
	if _, err := s.purchases.Upsert(p); err != nil {
		return http.StatusInternalServerError, err
	}
	if eventType != "ACTIVATED" && eventType != "RENEWED" {
		log.Printf("rustore: sub %s event=%s status=%s (без продления)", purchaseID, eventType, p.Status)
		return http.StatusOK, nil
	}
	if p.Status != "" && p.Status != "ACTIVE" {
		log.Printf("rustore: sub %s event=%s status=%s (не активна)", purchaseID, eventType, p.Status)
		return http.StatusOK, nil
	}
	_, days, known := s.ruStoreGrant(d.ProductCode)
	if !known || days <= 0 {
		log.Printf("rustore: sub %s неизвестный продукт %q", purchaseID, d.ProductCode)
		return http.StatusOK, nil
	}
	if accountID == "" {
		log.Printf("rustore: sub %s без developer_payload", purchaseID)
		return http.StatusOK, nil
	}
	if _, err := s.accounts.ByID(accountID); err != nil {
		log.Printf("rustore: sub %s неизвестный аккаунт %s", purchaseID, accountID)
		return http.StatusOK, nil
	}
	applied, err := s.ApplyPurchase(p, 0, days)
	if err != nil {
		return http.StatusInternalServerError, err
	}
	log.Printf("rustore: sub %s %s account=%s applied=%v days=%d", purchaseID, eventType, accountID, applied, days)
	return http.StatusOK, nil
}
