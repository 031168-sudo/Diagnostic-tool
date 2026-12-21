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

// decodeRuStoreData parses the notification "data" field into a generic map.
// RuStore sometimes changes field types between environments/versions (e.g.
// numeric ids instead of strings or string booleans), so we extract fields
// tolerantly instead of binding to strict Go struct types.
func decodeRuStoreData(data string) (map[string]any, error) {
	s := strings.TrimSpace(data)
	for i := 0; i < 2; i++ {
		if strings.HasPrefix(s, "\"") {
			var unquoted string
			if json.Unmarshal([]byte(s), &unquoted) == nil {
				s = strings.TrimSpace(unquoted)
				continue
			}
		}
		break
	}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, errors.New("пустой объект данных")
	}
	return m, nil
}

func jsonFieldString(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case json.Number:
		return t.String()
	case bool:
		if t {
			return "true"
		}
		return "false"
	default:
		return strings.TrimSpace(fmt.Sprint(t))
	}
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
	d, err := decodeRuStoreData(ev.Data)
	if err != nil {
		log.Printf("rustore: invoice data parse error: %v; data=%s", err, ev.Data)
		return http.StatusBadRequest, errors.New("некорректные данные платежа")
	}
	purchaseID := jsonFieldString(d, "purchase_id")
	if purchaseID == "" {
		return http.StatusBadRequest, errors.New("нет purchase_id")
	}
	status := strings.ToUpper(jsonFieldString(d, "status_new"))
	productCode := jsonFieldString(d, "product_code")
	accountID := parseDeveloperPayload(jsonFieldString(d, "developer_payload"))
	p := Purchase{
		Key:            "invoice:" + purchaseID,
		PurchaseID:     purchaseID,
		AccountID:      accountID,
		ProductCode:    productCode,
		Kind:           "invoice",
		Status:         status,
		InvoiceID:      jsonFieldString(d, "invoice_id"),
		OrderID:        jsonFieldString(d, "order_id"),
		PurchaseToken:  jsonFieldString(d, "purchase_token"),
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
	credits, subDays, known := s.ruStoreGrant(productCode)
	if !known {
		log.Printf("rustore: invoice %s неизвестный продукт %q", purchaseID, productCode)
		return http.StatusOK, nil
	}
	if subDays > 0 && credits == 0 {
		// Subscription payments are granted from SUBSCRIPTION_EVENT, not here.
		log.Printf("rustore: invoice %s продукт-подписка %q (начисление по событию подписки)", purchaseID, productCode)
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
	d, err := decodeRuStoreData(ev.Data)
	if err != nil {
		log.Printf("rustore: subscription data parse error: %v; data=%s", err, ev.Data)
		return http.StatusBadRequest, errors.New("некорректные данные подписки")
	}
	purchaseID := jsonFieldString(d, "purchase_id")
	if purchaseID == "" {
		return http.StatusBadRequest, errors.New("нет purchase_id")
	}
	eventType := strings.ToUpper(jsonFieldString(d, "subscription_event_type"))
	invoiceID := jsonFieldString(d, "invoice_id")
	idPart := invoiceID
	if idPart == "" {
		idPart = jsonFieldString(d, "event_time")
	}
	if idPart == "" {
		idPart = strings.TrimSpace(env.ID)
	}
	productCode := jsonFieldString(d, "product_code")
	status := strings.ToUpper(jsonFieldString(d, "status_new"))
	accountID := parseDeveloperPayload(jsonFieldString(d, "developer_payload"))
	if accountID == "" {
		if prev, ok := s.purchases.FindByAccountPurchase(purchaseID); ok {
			accountID = prev.AccountID
		}
	}
	p := Purchase{
		Key:            "sub:" + purchaseID + ":" + eventType + ":" + idPart,
		PurchaseID:     purchaseID,
		AccountID:      accountID,
		ProductCode:    productCode,
		Kind:           "subscription",
		Status:         status,
		EventType:      eventType,
		InvoiceID:      invoiceID,
		OrderID:        jsonFieldString(d, "order_id"),
		NotificationID: env.ID,
		Environment:    envLabel,
	}
	if _, err := s.purchases.Upsert(p); err != nil {
		return http.StatusInternalServerError, err
	}
	if eventType != "ACTIVATED" && eventType != "RENEWED" {
		log.Printf("rustore: sub %s event=%s status=%s (без продления)", purchaseID, eventType, status)
		return http.StatusOK, nil
	}
	if status != "" && status != "ACTIVE" {
		log.Printf("rustore: sub %s event=%s status=%s (не активна)", purchaseID, eventType, status)
		return http.StatusOK, nil
	}
	_, days, known := s.ruStoreGrant(productCode)
	if !known || days <= 0 {
		log.Printf("rustore: sub %s неизвестный продукт %q", purchaseID, productCode)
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
