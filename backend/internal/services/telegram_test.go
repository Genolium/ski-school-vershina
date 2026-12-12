package services

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"ski-school-backend/internal/config"
	"ski-school-backend/internal/models"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func resetTelegramTestState(t *testing.T, fallback string) {
	t.Helper()
	origFallback := defaultTelegramAPIBase
	origDelay := telegramRetryDelay
	defaultTelegramAPIBase = fallback
	telegramRetryDelay = time.Millisecond

	migratedChatsMu.Lock()
	migratedChats = make(map[string]string)
	migratedChatsMu.Unlock()

	t.Cleanup(func() {
		defaultTelegramAPIBase = origFallback
		telegramRetryDelay = origDelay
		migratedChatsMu.Lock()
		migratedChats = make(map[string]string)
		migratedChatsMu.Unlock()
	})
}

func TestSendTelegramNotification_HTMLAndEscaping(t *testing.T) {
	resetTelegramTestState(t, "")

	var gotChatID, gotText, gotParseMode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm failed: %v", err)
		}
		gotChatID = r.FormValue("chat_id")
		gotText = r.FormValue("text")
		gotParseMode = r.FormValue("parse_mode")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	cfg := &config.Config{
		TelegramToken:     "123:test-token",
		TelegramChatID:    "-10012345",
		TelegramAPIServer: srv.URL,
	}
	app := &models.Application{
		ID:     42,
		Name:   "Иван <script>&_test*",
		Phone:  "+7 (999) 123-45-67",
		Tariff: "Individual & Pro",
	}

	SendTelegramNotification(cfg, app)

	if gotChatID != "-10012345" {
		t.Fatalf("expected chat_id -10012345, got %q", gotChatID)
	}
	if gotParseMode != "HTML" {
		t.Fatalf("expected parse_mode HTML, got %q", gotParseMode)
	}
	if !strings.Contains(gotText, "Иван &lt;script&gt;&amp;_test*") {
		t.Fatalf("expected HTML-escaped name in text, got %q", gotText)
	}
	if !strings.Contains(gotText, "<code>+79991234567</code>") {
		t.Fatalf("expected normalized phone in <code>, got %q", gotText)
	}
	if !strings.Contains(gotText, "Individual &amp; Pro") {
		t.Fatalf("expected escaped tariff, got %q", gotText)
	}
}

func TestSendTelegramMessage_MigratesSupergroupChatID(t *testing.T) {
	resetTelegramTestState(t, "")

	var seenChatIDs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		chatID := r.FormValue("chat_id")
		seenChatIDs = append(seenChatIDs, chatID)
		w.Header().Set("Content-Type", "application/json")
		if chatID == "-5057236024" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":          false,
				"error_code":  400,
				"description": "Bad Request: group chat was upgraded to a supergroup chat",
				"parameters": map[string]any{
					"migrate_to_chat_id": int64(-1003310537079),
				},
			})
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	cfg := &config.Config{
		TelegramToken:     "123:test-token",
		TelegramChatID:    "-5057236024",
		TelegramAPIServer: srv.URL,
	}

	if err := sendTelegramMessage(cfg, "first", "notification"); err != nil {
		t.Fatalf("expected migration retry to succeed, got %v", err)
	}
	if err := sendTelegramMessage(cfg, "second", "notification"); err != nil {
		t.Fatalf("expected cached migrated chat ID to succeed, got %v", err)
	}

	want := []string{"-5057236024", "-1003310537079", "-1003310537079"}
	if len(seenChatIDs) != len(want) {
		t.Fatalf("expected %v, got %v", want, seenChatIDs)
	}
	for i := range want {
		if seenChatIDs[i] != want[i] {
			t.Fatalf("call %d: expected %q, got %q (all=%v)", i, want[i], seenChatIDs[i], seenChatIDs)
		}
	}
}

func TestSendTelegramMessage_FallbackToSecondaryBase(t *testing.T) {
	var primaryCalls atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryCalls.Add(1)
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("bad gateway"))
	}))
	defer primary.Close()

	var fallbackCalls atomic.Int32
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer fallback.Close()

	resetTelegramTestState(t, fallback.URL)

	cfg := &config.Config{
		TelegramToken:     "123:test-token",
		TelegramChatID:    "-1003310537079",
		TelegramAPIServer: primary.URL,
	}

	if err := sendTelegramMessage(cfg, "hello", "notification"); err != nil {
		t.Fatalf("expected fallback server to succeed, got %v", err)
	}
	if primaryCalls.Load() != 3 {
		t.Fatalf("expected 3 primary attempts before fallback, got %d", primaryCalls.Load())
	}
	if fallbackCalls.Load() != 1 {
		t.Fatalf("expected 1 fallback attempt, got %d", fallbackCalls.Load())
	}
}

func TestRedactToken(t *testing.T) {
	token := "8599721759:SECRET_TOKEN"
	msg := `Post "https://api.telegram.org/bot8599721759:SECRET_TOKEN/sendMessage": i/o timeout`
	got := redactToken(msg, token)
	if strings.Contains(got, token) {
		t.Fatalf("token was not redacted: %q", got)
	}
	if !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] placeholder: %q", got)
	}
}

func TestSendTelegramStatusUpdate_HTML(t *testing.T) {
	resetTelegramTestState(t, "")

	var gotText string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotText = r.FormValue("text")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	cfg := &config.Config{
		TelegramToken:     "123:test-token",
		TelegramChatID:    "-1003310537079",
		TelegramAPIServer: srv.URL,
	}
	app := &models.Application{
		ID:     7,
		Name:   "Мария & Co",
		Phone:  "+7 900 000-00-00",
		Status: models.StatusContacted,
	}

	SendTelegramStatusUpdate(cfg, app, "pending")

	if !strings.Contains(gotText, "Мария &amp; Co") {
		t.Fatalf("expected escaped name, got %q", gotText)
	}
	if !strings.Contains(gotText, "Новая → Связались") {
		t.Fatalf("expected Russian status transition, got %q", gotText)
	}
}
