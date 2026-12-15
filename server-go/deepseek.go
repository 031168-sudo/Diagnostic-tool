package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type Usage struct {
	PromptTokens          int `json:"prompt_tokens"`
	CompletionTokens      int `json:"completion_tokens"`
	TotalTokens           int `json:"total_tokens"`
	PromptCacheHitTokens  int `json:"prompt_cache_hit_tokens"`
	PromptCacheMissTokens int `json:"prompt_cache_miss_tokens"`
}

type DeepSeek struct {
	http    *http.Client
	baseURL string
	model   string
	keyFile string

	mu     sync.RWMutex
	apiKey string
	source string
}

func NewDeepSeek(baseURL, apiKey, model, keyFile string) *DeepSeek {
	d := &DeepSeek{
		http:    &http.Client{Timeout: 15 * time.Minute},
		baseURL: strings.TrimRight(baseURL, "/"),
		model:   model,
		keyFile: keyFile,
		apiKey:  strings.TrimSpace(apiKey),
		source:  "env",
	}
	if d.apiKey == "" {
		d.source = ""
	}
	if keyFile != "" {
		if b, err := os.ReadFile(keyFile); err == nil {
			if key := strings.TrimSpace(string(b)); key != "" {
				d.apiKey = key
				d.source = "file"
			}
		}
	}
	return d
}

// Key returns the current API key. Safe for concurrent use.
func (d *DeepSeek) Key() string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.apiKey
}

func (d *DeepSeek) KeyStatus() (masked, source string) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return maskKey(d.apiKey), d.source
}

// SetKey validates nothing: the caller must verify the key with the provider first.
func (d *DeepSeek) SetKey(key string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return errors.New("пустой ключ")
	}
	if d.keyFile == "" {
		return errors.New("файл для ключа не настроен")
	}
	tmp := d.keyFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(key+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, d.keyFile); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	d.mu.Lock()
	d.apiKey = key
	d.source = "file"
	d.mu.Unlock()
	return nil
}

var errKeyRejected = errors.New("провайдер отклонил ключ")

// ValidateKey checks the key against the provider's /models endpoint without storing it.
func (d *DeepSeek) ValidateKey(ctx context.Context, key string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+"/models", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(key))
	resp, err := d.http.Do(req)
	if err != nil {
		return fmt.Errorf("не удалось проверить ключ: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("%w (HTTP %d)", errKeyRejected, resp.StatusCode)
	default:
		return fmt.Errorf("провайдер вернул HTTP %s", resp.Status)
	}
}

func maskKey(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 8 {
		return "****"
	}
	return key[:3] + "…" + key[len(key)-4:]
}

func (d *DeepSeek) Enabled() bool {
	return d != nil && d.baseURL != "" && d.Key() != ""
}

func (d *DeepSeek) Chat(ctx context.Context, messages []ChatMessage, jsonMode bool) (string, Usage, error) {
	body := map[string]any{
		"model":      d.model,
		"messages":   messages,
		"stream":     false,
		"max_tokens": 8192,
	}
	if jsonMode {
		body["response_format"] = map[string]string{"type": "json_object"}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return "", Usage{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.baseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return "", Usage{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+d.Key())

	resp, err := d.http.Do(req)
	if err != nil {
		return "", Usage{}, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return "", Usage{}, err
	}
	if resp.StatusCode != http.StatusOK {
		var wrap struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &wrap) == nil && wrap.Error.Message != "" {
			return "", Usage{}, fmt.Errorf("%s", wrap.Error.Message)
		}
		return "", Usage{}, fmt.Errorf("DeepSeek HTTP %s: %s", resp.Status, strings.TrimSpace(string(data)))
	}

	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage Usage `json:"usage"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", Usage{}, err
	}
	if len(out.Choices) == 0 {
		return "", Usage{}, fmt.Errorf("DeepSeek вернул пустой ответ")
	}
	return out.Choices[0].Message.Content, out.Usage, nil
}

type Transcriber struct {
	http    *http.Client
	baseURL string
	apiKey  string
	model   string
	lang    string
}

func (t *Transcriber) Enabled() bool {
	return t != nil && t.baseURL != "" && t.model != ""
}

func (t *Transcriber) Transcribe(ctx context.Context, filename string, content []byte) (string, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if err := w.WriteField("model", t.model); err != nil {
		return "", err
	}
	if t.lang != "" {
		if err := w.WriteField("language", t.lang); err != nil {
			return "", err
		}
	}
	part, err := w.CreateFormFile("file", filename)
	if err != nil {
		return "", err
	}
	if _, err := part.Write(content); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.baseURL+"/audio/transcriptions", &buf)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	if t.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+t.apiKey)
	}

	resp, err := t.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %s: %s", resp.Status, strings.TrimSpace(string(data)))
	}
	var out struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.Text), nil
}
