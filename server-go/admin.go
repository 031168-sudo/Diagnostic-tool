package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

//go:embed admin/index.html admin/admin.js admin/admin.css
var adminFiles embed.FS

type keyValidator func(ctx context.Context, key string) error

func (s *Server) registerAdmin(mux *http.ServeMux) {
	mux.Handle("POST /v1/admin/login", s.withRateLimit(http.HandlerFunc(s.handleAdminLogin)))
	mux.HandleFunc("POST /v1/admin/logout", s.handleAdminLogout)
	// Admin authentication is independent of APP_TOKEN embedded in the APK.
	mux.Handle("GET /v1/admin/usage", s.withRateLimit(http.HandlerFunc(s.handleAdminUsage)))
	mux.Handle("GET /v1/admin/llm-key", s.withRateLimit(http.HandlerFunc(s.handleAdminLLMKeyGet)))
	mux.Handle("POST /v1/admin/llm-key", s.withRateLimit(http.HandlerFunc(s.handleAdminLLMKeySet)))
	mux.Handle("POST /v1/admin/grant", s.withRateLimit(http.HandlerFunc(s.handleAdminGrant)))
	for route, file := range map[string]string{
		"GET /admin":           "admin/index.html",
		"GET /admin/admin.js":  "admin/admin.js",
		"GET /admin/admin.css": "admin/admin.css",
	} {
		mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
			if s.cfg.AdminToken == "" {
				http.Error(w, "Админка отключена: настройте ADMIN_TOKEN на сервере", http.StatusServiceUnavailable)
				return
			}
			http.ServeFileFS(w, r, adminFiles, file)
		})
	}
}

const adminCookie = "__Host-diag-admin"
const adminCookieTest = "diag-admin-test"

// adminCookieName uses the __Host- prefix only when the cookie is Secure.
// ADMIN_COOKIE_INSECURE is intended for local HTTP test instances only.
func (s *Server) adminCookieName() string {
	if s.cfg.AdminCookieInsecure {
		return adminCookieTest
	}
	return adminCookie
}

func (s *Server) newAdminCookie(value string, maxAge int, expires time.Time) *http.Cookie {
	return &http.Cookie{
		Name:     s.adminCookieName(),
		Value:    value,
		Path:     "/",
		Secure:   !s.cfg.AdminCookieInsecure,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   maxAge,
		Expires:  expires,
	}
}

func (s *Server) adminSignature(value string) string {
	mac := hmac.New(sha256.New, []byte(s.cfg.AdminToken))
	mac.Write([]byte("diag-admin-session:" + value))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Server) adminSessionAllowed(r *http.Request) bool {
	if s.cfg.AdminToken == "" {
		return false
	}
	cookie, err := r.Cookie(s.adminCookieName())
	if err != nil {
		return false
	}
	parts := strings.Split(cookie.Value, ".")
	if len(parts) != 2 {
		return false
	}
	expires, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || expires <= time.Now().Unix() {
		return false
	}
	return hmac.Equal([]byte(parts[1]), []byte(s.adminSignature(parts[0])))
}

func (s *Server) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !adminAllowed(r, s.cfg.AdminToken) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "Неверный ADMIN_TOKEN или доступ отключён"})
		return
	}
	expires := time.Now().Add(30 * 24 * time.Hour)
	value := strconv.FormatInt(expires.Unix(), 10)
	http.SetCookie(w, s.newAdminCookie(value+"."+s.adminSignature(value), 30*24*60*60, expires))
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	http.SetCookie(w, s.newAdminCookie("", -1, time.Time{}))
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) adminAuthorized(r *http.Request) bool {
	return adminAllowed(r, s.cfg.AdminToken) || s.adminSessionAllowed(r)
}

type llmKeyStatus struct {
	Configured bool   `json:"configured"`
	Masked     string `json:"masked,omitempty"`
	Source     string `json:"source,omitempty"`
	Model      string `json:"model"`
}

func (s *Server) writeLLMKeyStatus(w http.ResponseWriter) {
	masked, source := s.ds.KeyStatus()
	writeJSON(w, http.StatusOK, llmKeyStatus{
		Configured: masked != "",
		Masked:     masked,
		Source:     source,
		Model:      s.ds.model,
	})
}

type grantResult struct {
	AccountID         string `json:"accountId"`
	Credits           int    `json:"credits"`
	FreeUsed          int    `json:"freeUsed"`
	FreeLimit         int    `json:"freeLimit"`
	SubscriptionUntil string `json:"subscriptionUntil"`
}

func (s *Server) handleAdminGrant(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.adminAuthorized(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "Нужен вход в админку"})
		return
	}
	if s.accounts == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Аккаунты не настроены на сервере"})
		return
	}
	var body struct {
		AccountID        string `json:"accountId"`
		Credits          int    `json:"credits"`
		SubscriptionDays int    `json:"subscriptionDays"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Некорректный JSON"})
		return
	}
	accountID := strings.TrimSpace(body.AccountID)
	if accountID == "" || (body.Credits <= 0 && body.SubscriptionDays <= 0) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Укажите accountId и credits или subscriptionDays"})
		return
	}
	if body.Credits < 0 || body.SubscriptionDays < 0 || body.Credits > 1_000_000 || body.SubscriptionDays > 3650 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Недопустимые значения credits/subscriptionDays"})
		return
	}
	a, _, err := s.accounts.Grant(accountID, body.Credits, body.SubscriptionDays)
	if errors.Is(err, errAccountNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	log.Printf("admin: начислено account=%s credits=+%d subDays=+%d", accountID, body.Credits, body.SubscriptionDays)
	writeJSON(w, http.StatusOK, grantResult{
		AccountID:         a.ID,
		Credits:           a.Credits,
		FreeUsed:          a.FreeUsed,
		FreeLimit:         s.accounts.freeLimit,
		SubscriptionUntil: a.SubscriptionUntil,
	})
}

func (s *Server) handleAdminLLMKeyGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.adminAuthorized(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "Нужен вход в админку"})
		return
	}
	if s.ds == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "LLM не настроен на сервере"})
		return
	}
	s.writeLLMKeyStatus(w)
}

func (s *Server) handleAdminLLMKeySet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.adminAuthorized(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "Нужен вход в админку"})
		return
	}
	if s.ds == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "LLM не настроен на сервере"})
		return
	}
	var body struct {
		Key string `json:"key"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Некорректный JSON"})
		return
	}
	key := strings.TrimSpace(body.Key)
	if len(key) < 8 || len(key) > 512 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Некорректная длина ключа"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	validate := s.keyValidator
	if validate == nil {
		validate = s.ds.ValidateKey
	}
	if err := validate(ctx, key); err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, errKeyRejected) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	if err := s.ds.SetKey(key); err != nil {
		log.Printf("admin: не удалось сохранить LLM-ключ: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Не удалось сохранить ключ на сервере"})
		return
	}
	log.Printf("admin: LLM-ключ обновлён (источник: file)")
	s.writeLLMKeyStatus(w)
}
