package services

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"ski-school-backend/internal/config"
	"ski-school-backend/internal/models"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	defaultTelegramAPIBase = "https://api.telegram.org"
	telegramRetryDelay     = 500 * time.Millisecond

	telegramHTTPClient = &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout: 5 * time.Second,
			DisableKeepAlives:   true,
		},
	}

	migratedChatsMu sync.RWMutex
	migratedChats   = make(map[string]string)
)

type telegramAPIResponse struct {
	OK          bool   `json:"ok"`
	ErrorCode   int    `json:"error_code"`
	Description string `json:"description"`
	Parameters  struct {
		MigrateToChatID int64 `json:"migrate_to_chat_id"`
	} `json:"parameters"`
}

// normalizePhoneNumber убирает все символы кроме цифр и + для кликабельности в Telegram
func normalizePhoneNumber(phone string) string {
	// Убираем все символы кроме цифр и +
	re := regexp.MustCompile(`[^\d+]`)
	normalized := re.ReplaceAllString(phone, "")
	return normalized
}

// getTariffOrAge возвращает тариф, если он есть, иначе возраст (для обратной совместимости)
func getTariffOrAge(application *models.Application) string {
	if application.Tariff != "" {
		return application.Tariff
	}
	if application.Age != "" {
		return application.Age
	}
	return "-"
}

func resolveTelegramChatID(chatID string) string {
	migratedChatsMu.RLock()
	defer migratedChatsMu.RUnlock()
	if migrated, ok := migratedChats[chatID]; ok && migrated != "" {
		return migrated
	}
	return chatID
}

func rememberMigratedChatID(oldID, newID string) {
	if oldID == "" || newID == "" || oldID == newID {
		return
	}
	migratedChatsMu.Lock()
	defer migratedChatsMu.Unlock()
	migratedChats[oldID] = newID
}

func telegramAPIBases(cfg *config.Config) []string {
	primary := strings.TrimRight(strings.TrimSpace(cfg.TelegramAPIServer), "/")
	if primary == "" {
		if defaultTelegramAPIBase != "" {
			return []string{defaultTelegramAPIBase}
		}
		return nil
	}
	if defaultTelegramAPIBase != "" && primary != defaultTelegramAPIBase {
		return []string{primary, defaultTelegramAPIBase}
	}
	return []string{primary}
}

func redactToken(msg, token string) string {
	if token == "" {
		return msg
	}
	return strings.ReplaceAll(msg, token, "[REDACTED]")
}

func postTelegramSendMessage(baseURL, token, chatID, message string) (int, *telegramAPIResponse, string, error) {
	apiURL := fmt.Sprintf("%s/bot%s/sendMessage", baseURL, token)

	params := url.Values{}
	params.Set("chat_id", chatID)
	params.Set("text", message)
	params.Set("parse_mode", "HTML")

	resp, err := telegramHTTPClient.PostForm(apiURL, params)
	if err != nil {
		return 0, nil, "", errors.New(redactToken(err.Error(), token))
	}
	defer resp.Body.Close()

	bodyBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if readErr != nil {
		return resp.StatusCode, nil, "", fmt.Errorf("read response body: %w", readErr)
	}

	var tgResp telegramAPIResponse
	if len(bodyBytes) > 0 {
		_ = json.Unmarshal(bodyBytes, &tgResp)
	}

	return resp.StatusCode, &tgResp, strings.TrimSpace(string(bodyBytes)), nil
}

func sendTelegramMessage(cfg *config.Config, message, contextLabel string) error {
	if cfg == nil || cfg.TelegramToken == "" || cfg.TelegramChatID == "" {
		log.Printf("Telegram not configured: token or chat_id missing")
		return errors.New("telegram not configured")
	}

	bases := telegramAPIBases(cfg)
	if len(bases) == 0 {
		return errors.New("no Telegram API base URL configured")
	}

	chatID := resolveTelegramChatID(cfg.TelegramChatID)
	migrated := false
	var lastErr error

	for _, baseURL := range bases {
		const maxAttemptsPerBase = 3
		for attempt := 1; attempt <= maxAttemptsPerBase; attempt++ {
			statusCode, tgResp, rawBody, err := postTelegramSendMessage(baseURL, cfg.TelegramToken, chatID, message)
			if err != nil {
				lastErr = fmt.Errorf("request to %s failed: %w", baseURL, err)
				log.Printf("Failed to send Telegram %s via %s (attempt %d/%d): %v", contextLabel, baseURL, attempt, maxAttemptsPerBase, lastErr)
				if attempt < maxAttemptsPerBase && telegramRetryDelay > 0 {
					time.Sleep(telegramRetryDelay)
				}
				continue
			}

			if statusCode == http.StatusOK && (tgResp == nil || tgResp.OK || tgResp.ErrorCode == 0) {
				log.Printf("Telegram %s sent successfully via %s", contextLabel, baseURL)
				return nil
			}

			if tgResp != nil && tgResp.Parameters.MigrateToChatID != 0 && !migrated {
				newChatID := strconv.FormatInt(tgResp.Parameters.MigrateToChatID, 10)
				log.Printf("Telegram chat %s migrated to supergroup %s; retrying %s", chatID, newChatID, contextLabel)
				rememberMigratedChatID(cfg.TelegramChatID, newChatID)
				rememberMigratedChatID(chatID, newChatID)
				chatID = newChatID
				migrated = true
				attempt--
				continue
			}

			desc := rawBody
			if tgResp != nil && tgResp.Description != "" {
				desc = tgResp.Description
			}
			lastErr = fmt.Errorf("Telegram API error via %s (status %d): %s", baseURL, statusCode, desc)
			log.Printf("Telegram %s failed: %v", contextLabel, lastErr)

			// 4xx (кроме 403/429, которые могут быть от прокси или лимита) не имеет смысла повторять
			if statusCode >= 400 && statusCode < 500 && statusCode != http.StatusForbidden && statusCode != http.StatusTooManyRequests {
				return lastErr
			}

			if attempt < maxAttemptsPerBase && telegramRetryDelay > 0 {
				time.Sleep(telegramRetryDelay)
			}
		}
	}

	return lastErr
}

// SendTelegramNotification отправляет уведомление в Telegram чат
func SendTelegramNotification(cfg *config.Config, application *models.Application) {
	if application == nil {
		return
	}
	if cfg == nil || cfg.TelegramToken == "" || cfg.TelegramChatID == "" {
		log.Printf("Telegram not configured: token or chat_id missing")
		return
	}

	// Нормализуем номер телефона для кликабельности
	normalizedPhone := normalizePhoneNumber(application.Phone)
	if normalizedPhone == "" {
		normalizedPhone = application.Phone
	}

	message := fmt.Sprintf(
		"🎿 <b>Новая заявка</b>\n\n"+
			"Имя: %s\n"+
			"Телефон: <code>%s</code>\n"+
			"Тариф: %s\n"+
			"Статус: Новая\n\n"+
			"ID заявки: %d",
		html.EscapeString(application.Name),
		html.EscapeString(normalizedPhone),
		html.EscapeString(getTariffOrAge(application)),
		application.ID,
	)

	_ = sendTelegramMessage(cfg, message, "notification")
}

// SendTelegramStatusUpdate отправляет уведомление об изменении статуса заявки
func SendTelegramStatusUpdate(cfg *config.Config, application *models.Application, oldStatus string) {
	if application == nil {
		return
	}
	if cfg == nil || cfg.TelegramToken == "" || cfg.TelegramChatID == "" {
		return
	}

	statusLabels := map[string]string{
		"pending":   "Новая",
		"contacted": "Связались",
		"completed": "Завершена",
		"cancelled": "Отменена",
	}

	newStatusLabel := statusLabels[string(application.Status)]
	if newStatusLabel == "" {
		newStatusLabel = string(application.Status)
	}
	oldStatusLabel := statusLabels[oldStatus]
	if oldStatusLabel == "" {
		oldStatusLabel = oldStatus
	}

	// Нормализуем номер телефона для кликабельности
	normalizedPhone := normalizePhoneNumber(application.Phone)
	if normalizedPhone == "" {
		normalizedPhone = application.Phone
	}

	message := fmt.Sprintf(
		"📝 <b>Обновление заявки</b>\n\n"+
			"ID: %d\n"+
			"Имя: %s\n"+
			"Телефон: <code>%s</code>\n"+
			"Статус: %s → %s",
		application.ID,
		html.EscapeString(application.Name),
		html.EscapeString(normalizedPhone),
		html.EscapeString(oldStatusLabel),
		html.EscapeString(newStatusLabel),
	)

	_ = sendTelegramMessage(cfg, message, "status update")
}
