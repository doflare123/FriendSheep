package main

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPushServerProcess запускается в отдельном процессе межсервисного теста.
// Подменяем только сеть Google. Запуск приложения и код FCM остаются штатными.
func TestPushServerProcess(t *testing.T) {
	endpoint := os.Getenv("PUSH_TEST_FCM_URL")
	if endpoint == "" {
		t.Skip("запускается из межсервисного теста push")
	}
	provider, err := url.Parse(endpoint)
	if err != nil || provider.Scheme != "http" || provider.Hostname() != "127.0.0.1" || provider.Port() == "" || provider.User != nil {
		t.Fatal("тестовый FCM должен слушать на локальном порту")
	}
	adc := filepath.Join(t.TempDir(), "test-adc.json")
	if err := os.WriteFile(adc, []byte(`{"type":"authorized_user","client_id":"test","client_secret":"test","refresh_token":"test"}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", adc)
	previous := http.DefaultTransport
	http.DefaultTransport = pushTestTransport{provider: provider, local: &http.Transport{}}
	t.Cleanup(func() { http.DefaultTransport = previous })
	if err := run(); err != nil {
		t.Fatal(err)
	}
}

type pushTestTransport struct {
	provider *url.URL
	local    *http.Transport
}

func (tr pushTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	switch req.URL.Hostname() {
	case "oauth2.googleapis.com", "accounts.google.com":
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"access_token":"test-access","token_type":"Bearer","expires_in":3600}`))}, nil
	case "fcm.googleapis.com":
		if req.Header.Get("Authorization") != "Bearer test-access" || req.URL.Scheme != "https" || req.Method != http.MethodPost || req.URL.Path != "/v1/projects/friendsheep-test/messages:send" {
			return nil, errors.New("неверный запрос FCM HTTP v1")
		}
		local := req.Clone(req.Context())
		local.URL.Scheme = tr.provider.Scheme
		local.URL.Host = tr.provider.Host
		local.Host = tr.provider.Host
		local.Header.Del("Authorization")
		return tr.local.RoundTrip(local)
	case "127.0.0.1":
		return tr.local.RoundTrip(req)
	default:
		return nil, errors.New("внешний запрос в тесте запрещён")
	}
}
