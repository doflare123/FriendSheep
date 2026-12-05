package reminders

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"time"
)

var channelCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{1,63}$`)

type DeliveryResult struct {
	ProviderMessageID string
}

type DeliveryRequest struct {
	TargetID       int64
	Notification   NotificationRecord
	IdempotencyKey string
	PushAddress    *PushAddress
	SendUntil      *time.Time
}

type DeliveryError struct {
	Code           string
	Retryable      bool
	Terminal       bool
	InvalidAddress bool
	Cause          error
}

func (e *DeliveryError) Error() string {
	if e == nil {
		return ""
	}
	if e.Cause != nil {
		return e.Code + ": " + e.Cause.Error()
	}
	return e.Code
}

func (e *DeliveryError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

type DeliveryChannel interface {
	Code() string
	Deliver(context.Context, DeliveryRequest) (DeliveryResult, error)
}

type ChannelRegistry struct {
	byCode map[string]DeliveryChannel
}

func NewChannelRegistry(channels ...DeliveryChannel) (*ChannelRegistry, error) {
	registry := &ChannelRegistry{byCode: make(map[string]DeliveryChannel, len(channels))}
	for _, channel := range channels {
		if channel == nil {
			return nil, fmt.Errorf("delivery channel не инициализирован")
		}
		code := channel.Code()
		if !channelCodePattern.MatchString(code) {
			return nil, fmt.Errorf("delivery channel вернул некорректный code %q", code)
		}
		if _, exists := registry.byCode[code]; exists {
			return nil, fmt.Errorf("delivery channel %q зарегистрирован повторно", code)
		}
		registry.byCode[code] = channel
	}
	return registry, nil
}

func (r *ChannelRegistry) Resolve(codes []string) ([]DeliveryChannel, error) {
	unique := make(map[string]struct{}, len(codes))
	resolved := make([]DeliveryChannel, 0, len(codes))
	for _, code := range codes {
		if _, seen := unique[code]; seen {
			continue
		}
		channel, ok := r.byCode[code]
		if !ok {
			return nil, &ClientError{Code: ErrorCodeInvalidChannel, Terminal: true}
		}
		unique[code] = struct{}{}
		resolved = append(resolved, channel)
	}
	sort.Slice(resolved, func(i, j int) bool {
		return resolved[i].Code() < resolved[j].Code()
	})
	return resolved, nil
}

func (r *ChannelRegistry) Channel(code string) (DeliveryChannel, bool) {
	if r == nil {
		return nil, false
	}
	channel, ok := r.byCode[code]
	return channel, ok
}

type InAppChannel struct{}

func (InAppChannel) Code() string {
	return ChannelCodeInApp
}

func (InAppChannel) Deliver(context.Context, DeliveryRequest) (DeliveryResult, error) {
	return DeliveryResult{}, nil
}

// PushAddress существует в reminders как transport-значение, чтобы пакет не
// зависел от реализации реестра устройств.
type PushAddress struct {
	Version         string
	Platform        string
	Provider        string
	ProviderProject string
	Environment     string
	ProviderToken   string
}

type PushMessage struct {
	Platform        string
	Provider        string
	ProviderProject string
	Environment     string
	ProviderToken   string
	Title           string
	Body            string
	Data            map[string]string
	SendUntil       time.Time
	IdempotencyKey  string
}

type PushSender interface {
	Send(context.Context, PushMessage) (DeliveryResult, error)
}

// PushChannel формирует нейтральное сообщение. Реальный provider adapter и его
// credentials намеренно не входят в четвёртый заход.
type PushChannel struct {
	sender PushSender
}

func NewPushChannel(sender PushSender) (*PushChannel, error) {
	if sender == nil {
		return nil, errors.New("push sender не настроен")
	}
	return &PushChannel{sender: sender}, nil
}

func (*PushChannel) Code() string { return ChannelCodePush }

func (c *PushChannel) Deliver(ctx context.Context, request DeliveryRequest) (DeliveryResult, error) {
	if c == nil || c.sender == nil || request.PushAddress == nil || request.SendUntil == nil {
		return DeliveryResult{}, &DeliveryError{Code: ErrorCodePushAdmission, Terminal: true}
	}
	return c.sender.Send(ctx, PushMessage{
		Platform:        request.PushAddress.Platform,
		Provider:        request.PushAddress.Provider,
		ProviderProject: request.PushAddress.ProviderProject,
		Environment:     request.PushAddress.Environment,
		ProviderToken:   request.PushAddress.ProviderToken,
		Title:           "friendSheep",
		Body:            "У вас новое уведомление",
		Data: map[string]string{
			"schemaVersion":  "1",
			"notificationId": request.Notification.ID,
			"action":         "open_notification",
		},
		SendUntil:      *request.SendUntil,
		IdempotencyKey: request.IdempotencyKey,
	})
}
