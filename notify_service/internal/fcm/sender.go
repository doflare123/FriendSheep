package fcm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"notify_service/internal/pushdevices"
	"notify_service/internal/reminders"
)

const scope = "https://www.googleapis.com/auth/firebase.messaging"
const maxResponse = 64 << 10

var projectID = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)

type Sender struct {
	client  *http.Client
	now     func() time.Time
	token   atomic.Pointer[oauth2.Token]
	refresh func(context.Context) (*oauth2.Token, error)
	allowed map[pushdevices.ProviderScope]bool
}

func New(ctx context.Context, scopes []pushdevices.ProviderScope) (*Sender, error) {
	sender := newSender(&http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, time.Now)
	sender.refresh = googleToken
	token, err := sender.refresh(ctx)
	if err != nil {
		return nil, errors.New("FCM: не удалось получить OAuth-токен через Application Default Credentials")
	}
	sender.token.Store(token)
	sender.allowed = make(map[pushdevices.ProviderScope]bool)
	for _, pair := range scopes {
		sender.allowed[pair] = true
	}
	return sender, nil
}

// Источник Google сохраняет переданный контекст для последующих обновлений.
// Между попытками сохраняем только токен, чтобы обновление учитывало текущий lease.
func googleToken(ctx context.Context) (*oauth2.Token, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	source, err := google.DefaultTokenSource(ctx, scope)
	if err != nil {
		return nil, err
	}
	return source.Token()
}

func newSender(client *http.Client, now func() time.Time) *Sender {
	return &Sender{client: client, now: now}
}

func (s *Sender) Send(ctx context.Context, m reminders.PushMessage) (reminders.DeliveryResult, error) {
	var result reminders.DeliveryResult
	pair := pushdevices.ProviderScope{Project: m.ProviderProject, Environment: m.Environment}
	if m.Provider != "fcm" || !projectID.MatchString(m.ProviderProject) || (s.allowed != nil && !s.allowed[pair]) {
		return result, terminal("fcm_config")
	}
	if !s.now().Before(m.SendUntil) {
		return result, terminal(reminders.ErrorCodePushDeliveryExpired)
	}
	token := s.token.Load()
	if !token.Valid() && s.refresh != nil {
		var err error
		token, err = s.refresh(ctx)
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		if err != nil {
			return result, temporary("fcm_auth", time.Minute)
		}
		s.token.Store(token)
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	// Обновление OAuth может занять часть оставшегося окна.
	remaining := m.SendUntil.Sub(s.now())
	if remaining <= 0 {
		return result, terminal(reminders.ErrorCodePushDeliveryExpired)
	}
	message := map[string]any{
		"token":        m.ProviderToken,
		"notification": map[string]string{"title": m.Title, "body": m.Body},
		"data":         m.Data,
	}
	switch m.Platform {
	case "android":
		message["android"] = map[string]string{"ttl": strconv.FormatInt(int64(remaining/time.Second), 10) + "s"}
	case "ios":
		message["apns"] = map[string]any{"headers": map[string]string{"apns-expiration": strconv.FormatInt(m.SendUntil.Unix(), 10)}}
	default:
		return result, terminal("fcm_payload")
	}
	body, err := json.Marshal(map[string]any{"message": message})
	if err != nil {
		return result, terminal("fcm_payload")
	}
	endpoint := "https://fcm.googleapis.com/v1/projects/" + m.ProviderProject + "/messages:send"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return result, terminal("fcm_config")
	}
	req.Header.Set("Content-Type", "application/json")
	if token != nil {
		token.SetAuthHeader(req)
	}
	response, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return result, temporary(reminders.ErrorCodeTimeout, 0)
		}
		return result, temporary("fcm_transport", 0)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxResponse+1))
	var reply struct {
		Name  string
		Error struct {
			Details []struct {
				Type      string `json:"@type"`
				ErrorCode string
			}
		}
	}
	valid := err == nil && len(raw) <= maxResponse && json.Unmarshal(raw, &reply) == nil
	switch response.StatusCode {
	case http.StatusOK:
		if !valid || strings.TrimSpace(reply.Name) == "" {
			return result, temporary("fcm_response", 0)
		}
		return reminders.DeliveryResult{ProviderMessageID: reply.Name}, nil
	case http.StatusNotFound:
		if valid {
			for _, detail := range reply.Error.Details {
				if detail.Type == "type.googleapis.com/google.firebase.fcm.v1.FcmError" && detail.ErrorCode == "UNREGISTERED" {
					return result, &reminders.DeliveryError{Code: "fcm_invalid_address", Terminal: true, InvalidAddress: true}
				}
			}
		}
		return result, temporary("fcm_config", time.Minute)
	case http.StatusUnauthorized:
		s.token.CompareAndSwap(token, nil)
		return result, temporary("fcm_config", time.Minute)
	case http.StatusForbidden:
		return result, temporary("fcm_config", time.Minute)
	case http.StatusTooManyRequests:
		return result, temporary("fcm_quota", max(time.Minute, retryAfter(response.Header.Get("Retry-After"), s.now())))
	case http.StatusBadRequest:
		return result, terminal("fcm_payload")
	default:
		if response.StatusCode >= 500 || response.StatusCode == http.StatusRequestTimeout {
			return result, temporary("fcm_unavailable", retryAfter(response.Header.Get("Retry-After"), s.now()))
		}
		return result, terminal("fcm_config")
	}
}

func terminal(code string) *reminders.DeliveryError {
	return &reminders.DeliveryError{Code: code, Terminal: true}
}

func temporary(code string, delay time.Duration) *reminders.DeliveryError {
	return &reminders.DeliveryError{Code: code, Retryable: true, RetryAfter: delay}
}

func retryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil {
		// Достаточно значения, превышающего максимальное окно напоминания.
		return time.Duration(min(seconds, 28*24*3600)) * time.Second
	}
	if until, err := http.ParseTime(value); err == nil {
		return max(0, until.Sub(now))
	}
	return 0
}
