package reminders

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"
)

type deliveryDispatcherStore interface {
	ClaimDeliveryTarget(context.Context, time.Time, time.Duration) (*DeliveryTarget, error)
	MarkDeliveryDelivered(context.Context, DeliveryTarget, DeliveryResult, time.Time) error
	RescheduleDelivery(context.Context, DeliveryTarget, time.Time, string, time.Time) error
	MarkDeliveryTerminal(context.Context, DeliveryTarget, string, time.Time) error
}

type pushDeliveryDispatcherStore interface {
	deliveryDispatcherStore
	VerifyPushDelivery(context.Context, DeliveryTarget, string, time.Time) (PushGateStatus, error)
	MarkPushDeliveryDelivered(context.Context, DeliveryTarget, DeliveryResult, time.Time) error
	ReschedulePushDelivery(context.Context, DeliveryTarget, time.Time, string, time.Time) error
	MarkPushDeliveryTerminal(context.Context, DeliveryTarget, string, time.Time) error
	FinalizeInvalidPushAddress(context.Context, DeliveryTarget, string, time.Time, string, Clock, PushInvalidateFunc) error
}

type PushAuthorizeFunc func(context.Context, string, string, uint64) (PushAddress, bool, error)

type PushInvalidateFunc func(context.Context, *sql.Tx, string, string, uint64, string) (bool, error)

type PushDispatchDependencies struct {
	Authorize  PushAuthorizeFunc
	Invalidate PushInvalidateFunc
}

type Dispatcher struct {
	logger        *slog.Logger
	store         deliveryDispatcherStore
	pushStore     pushDeliveryDispatcherStore
	channels      *ChannelRegistry
	clock         Clock
	delaySource   DelaySource
	retryBackoff  ExponentialBackoff
	leaseDuration time.Duration
	scanInterval  time.Duration
	push          *PushDispatchDependencies
	pushCounters  pushCounters
}

func NewDispatcher(logger *slog.Logger, store deliveryDispatcherStore, channels *ChannelRegistry, clock Clock, delaySource DelaySource, retryBackoff ExponentialBackoff, leaseDuration time.Duration, scanInterval time.Duration) *Dispatcher {
	if logger == nil {
		logger = slog.Default()
	}
	return &Dispatcher{
		logger:        logger,
		store:         store,
		channels:      channels,
		clock:         clock,
		delaySource:   delaySource,
		retryBackoff:  retryBackoff,
		leaseDuration: leaseDuration,
		scanInterval:  scanInterval,
	}
}

func NewDispatcherWithPush(logger *slog.Logger, store pushDeliveryDispatcherStore, channels *ChannelRegistry, clock Clock, delaySource DelaySource, retryBackoff ExponentialBackoff, leaseDuration time.Duration, scanInterval time.Duration, push PushDispatchDependencies) (*Dispatcher, error) {
	if push.Authorize == nil || push.Invalidate == nil {
		return nil, errors.New("push dispatch dependencies не настроены")
	}
	dispatcher := NewDispatcher(logger, store, channels, clock, delaySource, retryBackoff, leaseDuration, scanInterval)
	dispatcher.push = &push
	dispatcher.pushStore = store
	return dispatcher, nil
}

func (d *Dispatcher) Run(ctx context.Context) {
	for {
		processed, err := d.ProcessNext(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			d.logger.Warn("delivery dispatcher step failed", "error_code", errorCode(err))
			if !waitForDelay(ctx, d.delaySource, d.retryBackoff.Delay(1)) {
				return
			}
			continue
		}
		delay := d.scanInterval
		if processed {
			delay = 0
		}
		if !waitForDelay(ctx, d.delaySource, delay) {
			return
		}
	}
}

func (d *Dispatcher) ProcessNext(ctx context.Context) (bool, error) {
	target, err := d.store.ClaimDeliveryTarget(ctx, d.clock.Now(), d.leaseDuration)
	if err != nil || target == nil {
		return false, err
	}

	channel, found := d.channels.Channel(target.ChannelCode)
	if !found {
		if err := d.store.MarkDeliveryTerminal(ctx, *target, ErrorCodeInvalidChannel, d.clock.Now()); err != nil {
			return true, err
		}
		return true, nil
	}
	if target.ChannelCode == ChannelCodePush {
		return true, d.processPush(ctx, *target, channel)
	}

	result, deliveryErr := channel.Deliver(ctx, DeliveryRequest{
		TargetID:       target.ID,
		Notification:   target.Notification,
		IdempotencyKey: target.IdempotencyKey,
	})
	if deliveryErr == nil {
		if err := d.store.MarkDeliveryDelivered(ctx, *target, result, d.clock.Now()); err != nil {
			return true, err
		}
		d.logger.Info(
			"delivery target delivered",
			"delivery_target_id", target.ID,
			"channel", target.ChannelCode,
			"attempt", target.AttemptCount,
		)
		return true, nil
	}
	if errors.Is(deliveryErr, context.Canceled) {
		return true, deliveryErr
	}

	errorCode, retryable := classifyDeliveryError(deliveryErr)
	if !retryable {
		if err := d.store.MarkDeliveryTerminal(ctx, *target, errorCode, d.clock.Now()); err != nil {
			return true, err
		}
		d.logger.Warn(
			"delivery target terminal failure",
			"delivery_target_id", target.ID,
			"channel", target.ChannelCode,
			"attempt", target.AttemptCount,
			"error_code", errorCode,
		)
		return true, nil
	}

	now := d.clock.Now()
	nextAttempt := now.Add(d.retryBackoff.Delay(target.AttemptCount))
	if err := d.store.RescheduleDelivery(ctx, *target, nextAttempt, errorCode, now); err != nil {
		return true, err
	}
	d.logger.Warn(
		"delivery target scheduled for retry",
		"delivery_target_id", target.ID,
		"channel", target.ChannelCode,
		"attempt", target.AttemptCount,
		"error_code", errorCode,
		"retry_at", nextAttempt,
	)
	return true, nil
}

func (d *Dispatcher) processPush(ctx context.Context, target DeliveryTarget, channel DeliveryChannel) error {
	if d.push == nil || d.pushStore == nil {
		return d.store.MarkDeliveryTerminal(ctx, target, ErrorCodePushAdmission, d.clock.Now())
	}
	if target.InstallationID == "" || target.BindingID == "" || target.SendUntil == nil || target.LeaseUntil == nil {
		return d.pushStore.MarkPushDeliveryTerminal(ctx, target, ErrorCodePushAdmission, d.clock.Now())
	}
	now := d.clock.Now()
	if !now.Before(*target.SendUntil) {
		return d.pushStore.MarkPushDeliveryTerminal(ctx, target, ErrorCodePushDeliveryExpired, now)
	}

	attemptDeadline := earlierDispatchDeadline(*target.SendUntil, *target.LeaseUntil)
	if !now.Before(attemptDeadline) {
		return nil
	}
	attemptCtx, cancel := context.WithTimeout(ctx, attemptDeadline.Sub(now))
	address, found, err := d.push.Authorize(attemptCtx, target.InstallationID, target.BindingID, target.Notification.UserID)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return d.retryDelivery(ctx, target, ErrorCodePushAdmission, 0)
	}
	if !found {
		return d.pushStore.MarkPushDeliveryTerminal(ctx, target, ErrorCodePushBindingInactive, d.clock.Now())
	}

	gate, err := d.pushStore.VerifyPushDelivery(ctx, target, address.Version, d.clock.Now())
	if err != nil {
		return err
	}
	switch gate {
	case PushGateAllowed:
	case PushGateLeaseLost:
		return nil
	case PushGateExpired:
		return d.pushStore.MarkPushDeliveryTerminal(ctx, target, ErrorCodePushDeliveryExpired, d.clock.Now())
	case PushGateStaleSchedule:
		return d.pushStore.MarkPushDeliveryTerminal(ctx, target, ErrorCodePushScheduleStale, d.clock.Now())
	case PushGateBindingInactive:
		return d.pushStore.MarkPushDeliveryTerminal(ctx, target, ErrorCodePushBindingInactive, d.clock.Now())
	case PushGateAddressChanged:
		return d.retryDelivery(ctx, target, ErrorCodePushAddressChanged, 0)
	default:
		return errors.New("неизвестный результат допуска push delivery")
	}

	now = d.clock.Now()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !now.Before(*target.SendUntil) {
		return d.pushStore.MarkPushDeliveryTerminal(ctx, target, ErrorCodePushDeliveryExpired, now)
	}
	if !now.Before(*target.LeaseUntil) {
		return nil
	}
	attemptDeadline = earlierDispatchDeadline(*target.SendUntil, *target.LeaseUntil)
	attemptCtx, cancel = context.WithTimeout(ctx, attemptDeadline.Sub(now))
	result, deliveryErr := channel.Deliver(attemptCtx, DeliveryRequest{
		TargetID:       target.ID,
		Notification:   target.Notification,
		IdempotencyKey: target.IdempotencyKey,
		PushAddress:    &address,
		SendUntil:      target.SendUntil,
	})
	cancel()
	if deliveryErr == nil {
		d.pushCounters.accepted.Add(1)
		if err := d.pushStore.MarkPushDeliveryDelivered(ctx, target, result, d.clock.Now()); err != nil {
			return err
		}
		d.logger.Info("push delivery target delivered", "delivery_target_id", target.ID, "attempt", target.AttemptCount)
		return nil
	}
	if errors.Is(deliveryErr, context.Canceled) && ctx.Err() != nil {
		return ctx.Err()
	}

	var typedError *DeliveryError
	if errors.As(deliveryErr, &typedError) && typedError.InvalidAddress {
		d.pushCounters.invalidAddress.Add(1)
		errorCode := typedError.Code
		if errorCode == "" {
			errorCode = ErrorCodePushAddressInvalid
		}
		now = d.clock.Now()
		nextAttempt := now.Add(d.retryBackoff.Delay(target.AttemptCount))
		if !nextAttempt.Before(*target.SendUntil) {
			nextAttempt = time.Time{}
		}
		if err := d.pushStore.FinalizeInvalidPushAddress(ctx, target, address.Version, nextAttempt, errorCode, d.clock, d.push.Invalidate); err != nil {
			return err
		}
		return nil
	}

	if errors.Is(deliveryErr, context.DeadlineExceeded) {
		d.pushCounters.temporary.Add(1)
		return d.retryDelivery(ctx, target, ErrorCodeTimeout, 0)
	}
	errorCode, retryable := classifyDeliveryError(deliveryErr)
	if !retryable {
		d.pushCounters.rejected.Add(1)
		d.logger.Error("отправитель отклонил push", "error_code", errorCode)
		return d.pushStore.MarkPushDeliveryTerminal(ctx, target, errorCode, d.clock.Now())
	}
	d.pushCounters.temporary.Add(1)
	var retryAfter time.Duration
	if typedError != nil {
		retryAfter = typedError.RetryAfter
	}
	return d.retryDelivery(ctx, target, errorCode, retryAfter)
}

func (d *Dispatcher) retryDelivery(ctx context.Context, target DeliveryTarget, errorCode string, retryAfter time.Duration) error {
	now := d.clock.Now()
	nextAttempt := now.Add(max(retryAfter, d.retryBackoff.Delay(target.AttemptCount)))
	d.logger.Warn("временная ошибка push", "error_code", errorCode, "attempt", target.AttemptCount)
	if target.SendUntil != nil && !nextAttempt.Before(*target.SendUntil) {
		return d.pushStore.MarkPushDeliveryTerminal(ctx, target, ErrorCodePushDeliveryExpired, now)
	}
	return d.pushStore.ReschedulePushDelivery(ctx, target, nextAttempt, errorCode, now)
}

func earlierDispatchDeadline(left, right time.Time) time.Time {
	if left.Before(right) {
		return left
	}
	return right
}

func classifyDeliveryError(err error) (string, bool) {
	var deliveryErr *DeliveryError
	if errors.As(err, &deliveryErr) {
		code := deliveryErr.Code
		if code == "" {
			code = ErrorCodeUnexpectedStatus
		}
		return code, deliveryErr.Retryable && !deliveryErr.Terminal
	}
	return ErrorCodeUnexpectedStatus, true
}
