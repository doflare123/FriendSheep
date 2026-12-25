package fcm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"notify_service/internal/reminders"
)

func TestSenderSendsFCMHTTPV1Message(t *testing.T) {
	now := time.Date(2037, 4, 5, 6, 7, 8, 0, time.UTC)
	sendUntil := now.Add(95*time.Second + 900*time.Millisecond)
	client := &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodPost {
			t.Errorf("method = %q, want POST", request.Method)
		}
		if request.URL.String() != "https://fcm.googleapis.com/v1/projects/project-id/messages:send" {
			t.Errorf("URL = %q", request.URL)
		}
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Fatal(err)
		}
		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		message, ok := payload["message"].(map[string]any)
		if !ok {
			t.Fatalf("message = %#v", payload["message"])
		}
		if message["token"] != "device-token" {
			t.Errorf("token = %#v", message["token"])
		}
		data, _ := message["data"].(map[string]any)
		if data["schemaVersion"] != "1" || data["notificationId"] != "notification-42" || data["action"] != "open_notification" {
			t.Errorf("data = %#v", data)
		}
		android, _ := message["android"].(map[string]any)
		if android["ttl"] != "95s" {
			t.Errorf("android.ttl = %#v, want 95s", android["ttl"])
		}
		if _, found := message["apns"]; found {
			t.Errorf("android message unexpectedly has APNs payload")
		}
		return jsonResponse(http.StatusOK, `{"name":"projects/project-id/messages/message-123"}`), nil
	})}

	sender := newSender(client, func() time.Time { return now })
	result, err := sender.Send(context.Background(), testMessage(sendUntil))
	if err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	if result.ProviderMessageID != "projects/project-id/messages/message-123" {
		t.Errorf("ProviderMessageID = %q", result.ProviderMessageID)
	}
}

func TestSenderBuildsAPNsExpiration(t *testing.T) {
	now := time.Date(2037, 4, 5, 6, 7, 8, 0, time.UTC)
	sendUntil := now.Add(95*time.Second + 900*time.Millisecond)
	sender := newSender(&http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Fatal(err)
		}
		var payload struct {
			Message struct {
				APNS struct {
					Headers map[string]string `json:"headers"`
				} `json:"apns"`
			} `json:"message"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Message.APNS.Headers["apns-expiration"] != "2122524523" {
			t.Errorf("apns-expiration = %q", payload.Message.APNS.Headers["apns-expiration"])
		}
		return jsonResponse(http.StatusOK, `{"name":"projects/project-id/messages/message-ios"}`), nil
	})}, func() time.Time { return now })
	message := testMessage(sendUntil)
	message.Platform = "ios"
	if _, err := sender.Send(context.Background(), message); err != nil {
		t.Fatalf("Send() error = %v", err)
	}
}

func TestSenderUsesConfiguredOAuthTokenSource(t *testing.T) {
	now := time.Date(2037, 4, 5, 6, 7, 8, 0, time.UTC)
	sender := newSender(&http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		if got := request.Header.Get("Authorization"); got != "Bearer access-token" {
			t.Errorf("Authorization = %q", got)
		}
		return jsonResponse(http.StatusOK, `{"name":"projects/project-id/messages/message-auth"}`), nil
	})}, func() time.Time { return now })
	sender.refresh = func(context.Context) (*oauth2.Token, error) {
		return &oauth2.Token{AccessToken: "access-token"}, nil
	}
	if _, err := sender.Send(context.Background(), testMessage(now.Add(time.Minute))); err != nil {
		t.Fatalf("Send() error = %v", err)
	}
}

func TestSenderRefreshRespectsAttemptAndExpiry(t *testing.T) {
	now := time.Now()
	sender := newSender(&http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("после истечения окна запрос запрещён")
		return nil, nil
	})}, func() time.Time { return now })
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	sender.refresh = func(refreshCtx context.Context) (*oauth2.Token, error) {
		if refreshCtx != ctx {
			t.Fatal("обновление OAuth потеряло контекст попытки")
		}
		now = now.Add(time.Second)
		return &oauth2.Token{AccessToken: "access-token"}, nil
	}
	_, err := sender.Send(ctx, testMessage(now.Add(time.Second)))
	assertDeliveryError(t, err, reminders.ErrorCodePushDeliveryExpired, false, true, false, 0)
}

func TestSenderExpiresBeforeNetworkCall(t *testing.T) {
	now := time.Date(2037, 4, 5, 6, 7, 8, 0, time.UTC)
	called := false
	sender := newSender(&http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		called = true
		return nil, errors.New("transport must not be called")
	})}, func() time.Time { return now })
	_, err := sender.Send(context.Background(), testMessage(now))
	assertDeliveryError(t, err, reminders.ErrorCodePushDeliveryExpired, false, true, false, 0)
	if called {
		t.Fatal("истёкшая цель вызвала FCM")
	}
}

func TestSenderClassifiesFCMResponses(t *testing.T) {
	now := time.Date(2037, 4, 5, 6, 7, 8, 0, time.UTC)
	retryAt := now.Add(2 * time.Minute).Format(http.TimeFormat)
	tests := []struct {
		name       string
		response   *http.Response
		transport  error
		code       string
		retryable  bool
		terminal   bool
		invalid    bool
		retryAfter time.Duration
	}{
		{
			name:      "deadline after provider acceptance is retryable",
			transport: context.DeadlineExceeded,
			code:      reminders.ErrorCodeTimeout,
			retryable: true,
		},
		{
			name:       "quota honors retry-after seconds",
			response:   jsonResponseWithHeader(http.StatusTooManyRequests, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`, "Retry-After", "45"),
			code:       "fcm_quota",
			retryable:  true,
			retryAfter: time.Minute,
		},
		{
			name:       "quota honors retry-after date",
			response:   jsonResponseWithHeader(http.StatusTooManyRequests, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`, "Retry-After", retryAt),
			code:       "fcm_quota",
			retryable:  true,
			retryAfter: 2 * time.Minute,
		},
		{
			name:      "unavailable is retryable",
			response:  jsonResponse(http.StatusServiceUnavailable, `{"error":{"code":503,"status":"UNAVAILABLE"}}`),
			code:      "fcm_unavailable",
			retryable: true,
		},
		{
			name:     "unregistered invalidates address",
			response: jsonResponse(http.StatusNotFound, `{"error":{"code":404,"status":"NOT_FOUND","details":[{"@type":"type.googleapis.com/google.firebase.fcm.v1.FcmError","errorCode":"UNREGISTERED"}]}}`),
			code:     "fcm_invalid_address",
			terminal: true,
			invalid:  true,
		},
		{
			name:       "not found without unregistered detail keeps address",
			response:   jsonResponse(http.StatusNotFound, `{"error":{"code":404,"status":"NOT_FOUND"}}`),
			code:       "fcm_config",
			retryable:  true,
			retryAfter: time.Minute,
		},
		{
			name:     "untyped error never disables a device",
			response: jsonResponse(http.StatusNotFound, `{"error":{"details":[{"errorCode":"UNREGISTERED"}]}}`),
			code:     "fcm_config", retryable: true, retryAfter: time.Minute,
		},
		{
			name:     "empty success cannot confirm provider acceptance",
			response: jsonResponse(http.StatusOK, `{}`),
			code:     "fcm_response", retryable: true,
		},
		{
			name:     "payload error keeps address",
			response: jsonResponse(http.StatusBadRequest, `{"error":{"code":400,"status":"INVALID_ARGUMENT"}}`),
			code:     "fcm_payload",
			terminal: true,
		},
		{
			name:       "authentication error keeps address",
			response:   jsonResponse(http.StatusUnauthorized, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`),
			code:       "fcm_config",
			retryable:  true,
			retryAfter: time.Minute,
		},
		{
			name:       "wrong project keeps address",
			response:   jsonResponse(http.StatusForbidden, `{"error":{"code":403,"status":"PERMISSION_DENIED"}}`),
			code:       "fcm_config",
			retryable:  true,
			retryAfter: time.Minute,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sender := newSender(&http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return test.response, test.transport
			})}, func() time.Time { return now })
			_, err := sender.Send(context.Background(), testMessage(now.Add(time.Minute)))
			assertDeliveryError(t, err, test.code, test.retryable, test.terminal, test.invalid, test.retryAfter)
		})
	}
}

func TestSenderDoesNotExposeProviderTokenInError(t *testing.T) {
	now := time.Date(2037, 4, 5, 6, 7, 8, 0, time.UTC)
	sender := newSender(&http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusInternalServerError, `{"error":{"code":500,"message":"device-token must remain private"}}`), nil
	})}, func() time.Time { return now })
	_, err := sender.Send(context.Background(), testMessage(now.Add(time.Minute)))
	if strings.Contains(err.Error(), "device-token") {
		t.Fatalf("ошибка раскрывает токен: %v", err)
	}
}

func testMessage(sendUntil time.Time) reminders.PushMessage {
	return reminders.PushMessage{
		Platform: "android", Provider: "fcm", ProviderProject: "project-id", Environment: "test",
		ProviderToken: "device-token", Title: "friendSheep", Body: "У вас новое уведомление",
		Data:      map[string]string{"schemaVersion": "1", "notificationId": "notification-42", "action": "open_notification"},
		SendUntil: sendUntil, IdempotencyKey: "delivery-notification-42-push-installation-binding",
	}
}

func assertDeliveryError(t *testing.T, err error, code string, retryable, terminal, invalid bool, retryAfter time.Duration) {
	t.Helper()
	var deliveryErr *reminders.DeliveryError
	if !errors.As(err, &deliveryErr) {
		t.Fatalf("error = %T %v, want DeliveryError", err, err)
	}
	if deliveryErr.Code != code || deliveryErr.Retryable != retryable || deliveryErr.Terminal != terminal || deliveryErr.InvalidAddress != invalid || deliveryErr.RetryAfter != retryAfter {
		t.Fatalf("DeliveryError = %#v", deliveryErr)
	}
}

func jsonResponse(status int, body string) *http.Response {
	return jsonResponseWithHeader(status, body, "", "")
}

func jsonResponseWithHeader(status int, body, key, value string) *http.Response {
	headers := make(http.Header)
	if key != "" {
		headers.Set(key, value)
	}
	return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(bytes.NewBufferString(body))}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }
