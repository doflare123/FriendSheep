package reminders

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"fmt"
	"sync"
	"testing"
	"time"

	"notify_service/internal/pushdevices"
)

func TestStorePostgresMaterializesOneInboxAndPushTargetPerActiveBinding(t *testing.T) {
	db := requireReminderPostgres(t)
	now := time.Date(2036, 9, 2, 12, 0, 0, 0, time.UTC)
	source := uniqueReminderSource(t)
	eventID := uniqueReminderEventID()
	const userID uint64 = 991
	cleanupReminderFixture(t, db, source, eventID)

	installationOne := seedReminderPushBinding(t, db, userID, 1)
	installationTwo := seedReminderPushBinding(t, db, userID, 2)
	store := NewStore(db, mustReminderRegistry(t))
	start := now.Add(30 * time.Minute)
	intent := validReminderIntent(1, eventID, OperationScheduleUpsert, reminderTimePointer(start), []int{60}, now)
	if _, err := store.ApplySourceEvents(context.Background(), source, []ReminderIntent{intent}, now); err != nil {
		t.Fatalf("seed reminder job: %v", err)
	}
	job, err := store.ClaimDueJob(context.Background(), now, 30*time.Second)
	if err != nil || job == nil {
		t.Fatalf("ClaimDueJob() = job:%#v error:%v", job, err)
	}
	snapshot := RecipientSnapshot{
		EventID: eventID, Title: "Два телефона", StartTime: start, ReminderOffsetMinutes: 60,
		Recipients: []Recipient{{UserID: userID, Channels: []string{ChannelCodeInApp, ChannelCodePush, ChannelCodePush}}},
	}
	if users, err := store.MaterializeJob(context.Background(), *job, snapshot, fixedClock{now: now}); err != nil || users != 1 {
		t.Fatalf("MaterializeJob() = users:%d error:%v", users, err)
	}

	var notificationID string
	if err := db.QueryRow(`SELECT id FROM notify_service.notifications WHERE resource_id = $1 AND user_id = $2`, int64(eventID), int64(userID)).Scan(&notificationID); err != nil {
		t.Fatalf("load inbox notification: %v", err)
	}
	var inboxCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM notify_service.notifications WHERE resource_id = $1 AND user_id = $2`, int64(eventID), int64(userID)).Scan(&inboxCount); err != nil || inboxCount != 1 {
		t.Fatalf("inbox count = %d, error=%v; want one", inboxCount, err)
	}

	rows, err := db.Query(`
		SELECT channel_code, COALESCE(installation_id, ''), state, send_until
		FROM notify_service.notification_delivery_targets
		WHERE notification_id = $1`, notificationID)
	if err != nil {
		t.Fatalf("load delivery targets: %v", err)
	}
	defer rows.Close()
	type target struct {
		channel, state string
		sendUntil      sql.NullTime
	}
	targets := make(map[string]target)
	for rows.Next() {
		var installationID string
		var item target
		if err := rows.Scan(&item.channel, &installationID, &item.state, &item.sendUntil); err != nil {
			t.Fatalf("scan delivery target: %v", err)
		}
		if _, exists := targets[installationID]; exists {
			t.Fatalf("повторная цель для установки %q", installationID)
		}
		targets[installationID] = item
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate delivery targets: %v", err)
	}
	if len(targets) != 3 {
		t.Fatalf("delivery targets = %#v, want in_app and two push targets", targets)
	}
	if inApp := targets[""]; inApp.channel != ChannelCodeInApp || inApp.state != DeliveryStateDelivered || inApp.sendUntil.Valid {
		t.Fatalf("in_app target = %#v, want delivered legacy target", inApp)
	}
	for _, installationID := range []string{installationOne, installationTwo} {
		push := targets[installationID]
		if push.channel != ChannelCodePush || push.state != DeliveryStatePending ||
			!push.sendUntil.Valid || !push.sendUntil.Time.Equal(start) {
			t.Fatalf("push target for installation %q = %#v, want pending through event start", installationID, push)
		}
	}
	if target, err := store.ClaimDeliveryTarget(context.Background(), now.Add(time.Second), 30*time.Second); err != nil || target != nil {
		t.Fatalf("legacy dispatcher without push sender claimed target:%#v error:%v", target, err)
	}
}

func TestStorePostgresMaterializesInboxWithoutPushTargetWhenNoBindingExists(t *testing.T) {
	db := requireReminderPostgres(t)
	now := time.Date(2036, 9, 2, 12, 0, 0, 0, time.UTC)
	source := uniqueReminderSource(t)
	eventID := uniqueReminderEventID()
	const userID uint64 = 992
	cleanupReminderFixture(t, db, source, eventID)

	store := NewStore(db, mustReminderRegistry(t))
	start := now.Add(30 * time.Minute)
	intent := validReminderIntent(1, eventID, OperationScheduleUpsert, reminderTimePointer(start), []int{60}, now)
	if _, err := store.ApplySourceEvents(context.Background(), source, []ReminderIntent{intent}, now); err != nil {
		t.Fatalf("seed reminder job: %v", err)
	}
	job, err := store.ClaimDueJob(context.Background(), now, 30*time.Second)
	if err != nil || job == nil {
		t.Fatalf("ClaimDueJob() = job:%#v error:%v", job, err)
	}
	snapshot := RecipientSnapshot{EventID: eventID, Title: "Без телефона", StartTime: start, ReminderOffsetMinutes: 60,
		Recipients: []Recipient{{UserID: userID, Channels: []string{ChannelCodeInApp, ChannelCodePush}}}}
	if users, err := store.MaterializeJob(context.Background(), *job, snapshot, fixedClock{now: now}); err != nil || users != 1 {
		t.Fatalf("MaterializeJob() = users:%d error:%v", users, err)
	}
	var targetCount int
	if err := db.QueryRow(`
		SELECT COUNT(*) FROM notify_service.notification_delivery_targets target
		JOIN notify_service.notifications notification ON notification.id = target.notification_id
		WHERE notification.resource_id = $1 AND notification.user_id = $2`, int64(eventID), int64(userID)).Scan(&targetCount); err != nil || targetCount != 1 {
		t.Fatalf("targets without binding = %d, error=%v; want only in_app", targetCount, err)
	}
}

func TestStorePostgresPushTargetsRetryIndependentlyAcrossTwoDispatchers(t *testing.T) {
	db := requireReminderPostgres(t)
	now := time.Date(2036, 9, 2, 13, 0, 0, 0, time.UTC)
	source := uniqueReminderSource(t)
	eventID := uniqueReminderEventID()
	const userID uint64 = 993
	cleanupReminderFixture(t, db, source, eventID)
	installationOne := seedReminderPushBinding(t, db, userID, 11)
	installationTwo := seedReminderPushBinding(t, db, userID, 12)

	var mu sync.Mutex
	calls := make(map[string]int)
	sender := reminderPushSender(func(_ context.Context, message PushMessage) (DeliveryResult, error) {
		mu.Lock()
		defer mu.Unlock()
		calls[message.ProviderToken]++
		if message.ProviderToken == installationTwo && calls[message.ProviderToken] == 1 {
			return DeliveryResult{}, &DeliveryError{Code: "fcm_quota", Retryable: true, RetryAfter: time.Minute}
		}
		return DeliveryResult{ProviderMessageID: "accepted-" + message.ProviderToken}, nil
	})
	pushChannel, err := NewPushChannel(sender)
	if err != nil {
		t.Fatalf("NewPushChannel(): %v", err)
	}
	registry, err := NewChannelRegistry(InAppChannel{}, pushChannel)
	if err != nil {
		t.Fatalf("NewChannelRegistry(): %v", err)
	}
	store := NewStore(db, registry)
	start := now.Add(30 * time.Minute)
	intent := validReminderIntent(1, eventID, OperationScheduleUpsert, reminderTimePointer(start), []int{60}, now)
	if _, err := store.ApplySourceEvents(context.Background(), source, []ReminderIntent{intent}, now); err != nil {
		t.Fatalf("seed reminder job: %v", err)
	}
	job, err := store.ClaimDueJob(context.Background(), now, 30*time.Second)
	if err != nil || job == nil {
		t.Fatalf("ClaimDueJob() = job:%#v error:%v", job, err)
	}
	snapshot := RecipientSnapshot{EventID: eventID, Title: "Независимые попытки", StartTime: start, ReminderOffsetMinutes: 60,
		Recipients: []Recipient{{UserID: userID, Channels: []string{ChannelCodePush}}}}
	if users, err := store.MaterializeJob(context.Background(), *job, snapshot, fixedClock{now: now}); err != nil || users != 1 {
		t.Fatalf("MaterializeJob() = users:%d error:%v", users, err)
	}

	dependencies := PushDispatchDependencies{
		Authorize: func(_ context.Context, installationID, _ string, _ uint64) (PushAddress, bool, error) {
			var version string
			if err := db.QueryRow(`SELECT version::text FROM notify_service.push_device_installations WHERE installation_id = $1`, installationID).Scan(&version); err != nil {
				return PushAddress{}, false, err
			}
			return PushAddress{Version: version, Platform: "android", Provider: "fcm", ProviderProject: "project", Environment: "test", ProviderToken: installationID}, true, nil
		},
		Invalidate: func(context.Context, *sql.Tx, string, string, uint64, string) (bool, error) {
			return false, nil
		},
	}
	newDispatcher := func(at time.Time) *Dispatcher {
		dispatcher, dispatcherErr := NewDispatcherWithPush(discardReminderLogger(), store, registry, fixedClock{now: at}, RealDelaySource{}, ExponentialBackoff{Min: time.Second, Max: time.Minute}, 30*time.Second, time.Hour, dependencies)
		if dispatcherErr != nil {
			t.Fatalf("NewDispatcherWithPush(): %v", dispatcherErr)
		}
		return dispatcher
	}

	startWorkers := make(chan struct{})
	errorsChannel := make(chan error, 2)
	for range 2 {
		worker := newDispatcher(now)
		go func() {
			<-startWorkers
			processed, processErr := worker.ProcessNext(context.Background())
			if !processed && processErr == nil {
				processErr = fmt.Errorf("worker не получил push-цель")
			}
			errorsChannel <- processErr
		}()
	}
	close(startWorkers)
	for range 2 {
		if err := <-errorsChannel; err != nil {
			t.Fatalf("двухворкерная push доставка: %v", err)
		}
	}

	mu.Lock()
	if calls[installationOne] != 1 || calls[installationTwo] != 1 {
		mu.Unlock()
		t.Fatalf("первые вызовы push sender = %#v, want exactly one per installation", calls)
	}
	mu.Unlock()
	assertReminderPushTargetStates(t, db, eventID, map[string]string{installationOne: DeliveryStateDelivered, installationTwo: DeliveryStateRetryWait})

	if processed, err := newDispatcher(now.Add(time.Minute - time.Second)).ProcessNext(context.Background()); processed || err != nil {
		t.Fatalf("преждевременный повтор до Retry-After: processed=%t err=%v", processed, err)
	}
	retryWorker := newDispatcher(now.Add(time.Minute))
	manager := Manager{dispatcher: retryWorker, store: store}
	before, err := manager.PushMetrics(context.Background())
	if err != nil || before.Queued < 1 {
		t.Fatalf("метрики перед повтором: %+v, %v", before, err)
	}
	if processed, err := retryWorker.ProcessNext(context.Background()); !processed || err != nil {
		t.Fatalf("повтор сбойной push-цели = processed:%t error:%v", processed, err)
	}
	after, err := manager.PushMetrics(context.Background())
	if err != nil || after.Accepted != 1 || after.Queued != before.Queued-1 {
		t.Fatalf("метрики после повтора: %+v, %v", after, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls[installationOne] != 1 || calls[installationTwo] != 2 {
		t.Fatalf("push sender после повтора = %#v, want retry only failed target", calls)
	}
	assertReminderPushTargetStates(t, db, eventID, map[string]string{installationOne: DeliveryStateDelivered, installationTwo: DeliveryStateDelivered})
}

func TestStorePostgresPushDispatcherDoesNotSendAfterAddressVersionChanges(t *testing.T) {
	db := requireReminderPostgres(t)
	now := time.Date(2036, 9, 2, 14, 0, 0, 0, time.UTC)
	source := uniqueReminderSource(t)
	eventID := uniqueReminderEventID()
	const userID uint64 = 994
	cleanupReminderFixture(t, db, source, eventID)
	installationID := seedReminderPushBinding(t, db, userID, 21)

	calls := 0
	sender := reminderPushSender(func(context.Context, PushMessage) (DeliveryResult, error) {
		calls++
		return DeliveryResult{ProviderMessageID: "accepted"}, nil
	})
	pushChannel, err := NewPushChannel(sender)
	if err != nil {
		t.Fatalf("NewPushChannel(): %v", err)
	}
	registry, err := NewChannelRegistry(InAppChannel{}, pushChannel)
	if err != nil {
		t.Fatalf("NewChannelRegistry(): %v", err)
	}
	store := NewStore(db, registry)
	start := now.Add(30 * time.Minute)
	intent := validReminderIntent(1, eventID, OperationScheduleUpsert, reminderTimePointer(start), []int{60}, now)
	if _, err := store.ApplySourceEvents(context.Background(), source, []ReminderIntent{intent}, now); err != nil {
		t.Fatalf("seed reminder job: %v", err)
	}
	job, err := store.ClaimDueJob(context.Background(), now, 30*time.Second)
	if err != nil || job == nil {
		t.Fatalf("ClaimDueJob() = job:%#v error:%v", job, err)
	}
	snapshot := RecipientSnapshot{EventID: eventID, Title: "Смена адреса", StartTime: start, ReminderOffsetMinutes: 60,
		Recipients: []Recipient{{UserID: userID, Channels: []string{ChannelCodePush}}}}
	if users, err := store.MaterializeJob(context.Background(), *job, snapshot, fixedClock{now: now}); err != nil || users != 1 {
		t.Fatalf("MaterializeJob() = users:%d error:%v", users, err)
	}

	rotated := false
	dependencies := PushDispatchDependencies{
		Authorize: func(_ context.Context, id, _ string, _ uint64) (PushAddress, bool, error) {
			var version string
			if err := db.QueryRow(`SELECT version::text FROM notify_service.push_device_installations WHERE installation_id = $1`, id).Scan(&version); err != nil {
				return PushAddress{}, false, err
			}
			if !rotated {
				rotated = true
				if _, err := db.Exec(`UPDATE notify_service.push_device_installations SET version = '00000000-0000-4000-8002-000000000021'::uuid WHERE installation_id = $1`, id); err != nil {
					return PushAddress{}, false, err
				}
			}
			return PushAddress{Version: version, Platform: "android", Provider: "fcm", ProviderProject: "project", Environment: "test", ProviderToken: id}, true, nil
		},
		Invalidate: func(context.Context, *sql.Tx, string, string, uint64, string) (bool, error) { return false, nil },
	}
	newDispatcher := func(at time.Time) *Dispatcher {
		dispatcher, dispatcherErr := NewDispatcherWithPush(discardReminderLogger(), store, registry, fixedClock{now: at}, RealDelaySource{}, ExponentialBackoff{Min: time.Second, Max: time.Minute}, 30*time.Second, time.Hour, dependencies)
		if dispatcherErr != nil {
			t.Fatalf("NewDispatcherWithPush(): %v", dispatcherErr)
		}
		return dispatcher
	}
	if processed, err := newDispatcher(now).ProcessNext(context.Background()); !processed || err != nil {
		t.Fatalf("dispatch with stale address = processed:%t error:%v", processed, err)
	}
	if calls != 0 {
		t.Fatalf("sender called %d times for obsolete address", calls)
	}
	var state, errorCode string
	if err := db.QueryRow(`
		SELECT target.state, COALESCE(target.last_error_code, '')
		FROM notify_service.notification_delivery_targets target
		JOIN notify_service.notifications notification ON notification.id = target.notification_id
		WHERE notification.resource_id = $1 AND target.channel_code = $2 AND target.installation_id = $3`, int64(eventID), ChannelCodePush, installationID).Scan(&state, &errorCode); err != nil {
		t.Fatalf("load stale-address target: %v", err)
	}
	if state != DeliveryStateRetryWait || errorCode != ErrorCodePushAddressChanged {
		t.Fatalf("stale-address target = state:%q code:%q, want retry_wait/%q", state, errorCode, ErrorCodePushAddressChanged)
	}
	if processed, err := newDispatcher(now.Add(time.Second)).ProcessNext(context.Background()); !processed || err != nil {
		t.Fatalf("dispatch with current address = processed:%t error:%v", processed, err)
	}
	if calls != 1 {
		t.Fatalf("sender calls after current address = %d, want 1", calls)
	}
	assertReminderPushTargetStates(t, db, eventID, map[string]string{installationID: DeliveryStateDelivered})
}

func TestStorePostgresPushLeaseRecoveryRejectsDelayedResultAndKeepsRotatedAddress(t *testing.T) {
	db := requireReminderPostgres(t)
	now := time.Date(2036, 9, 2, 15, 0, 0, 0, time.UTC)
	source := uniqueReminderSource(t)
	eventID := uniqueReminderEventID()
	const userID uint64 = 995
	cleanupReminderFixture(t, db, source, eventID)
	installationID := seedReminderPushBinding(t, db, userID, 31)

	pushChannel, err := NewPushChannel(reminderPushSender(func(context.Context, PushMessage) (DeliveryResult, error) {
		return DeliveryResult{}, nil
	}))
	if err != nil {
		t.Fatalf("NewPushChannel(): %v", err)
	}
	registry, err := NewChannelRegistry(InAppChannel{}, pushChannel)
	if err != nil {
		t.Fatalf("NewChannelRegistry(): %v", err)
	}
	store := NewStore(db, registry)
	start := now.Add(30 * time.Minute)
	intent := validReminderIntent(1, eventID, OperationScheduleUpsert, reminderTimePointer(start), []int{60}, now)
	if _, err := store.ApplySourceEvents(context.Background(), source, []ReminderIntent{intent}, now); err != nil {
		t.Fatalf("seed reminder job: %v", err)
	}
	job, err := store.ClaimDueJob(context.Background(), now, 30*time.Second)
	if err != nil || job == nil {
		t.Fatalf("ClaimDueJob() = job:%#v error:%v", job, err)
	}
	snapshot := RecipientSnapshot{EventID: eventID, Title: "Восстановление lease", StartTime: start, ReminderOffsetMinutes: 60,
		Recipients: []Recipient{{UserID: userID, Channels: []string{ChannelCodePush}}}}
	if users, err := store.MaterializeJob(context.Background(), *job, snapshot, fixedClock{now: now}); err != nil || users != 1 {
		t.Fatalf("MaterializeJob() = users:%d error:%v", users, err)
	}

	first, err := store.ClaimDeliveryTarget(context.Background(), now, 30*time.Second)
	if err != nil || first == nil {
		t.Fatalf("first ClaimDeliveryTarget() = target:%#v error:%v", first, err)
	}
	recoveredAt := now.Add(30 * time.Second)
	recovered, err := store.ClaimDeliveryTarget(context.Background(), recoveredAt, 30*time.Second)
	if err != nil || recovered == nil {
		t.Fatalf("recovered ClaimDeliveryTarget() = target:%#v error:%v", recovered, err)
	}
	if recovered.ID != first.ID || recovered.LeaseToken == first.LeaseToken || recovered.IdempotencyKey != first.IdempotencyKey {
		t.Fatalf("recovered push target = %#v, first = %#v", recovered, first)
	}
	if err := store.MarkPushDeliveryDelivered(context.Background(), *first, DeliveryResult{ProviderMessageID: "late"}, recoveredAt.Add(time.Second)); err == nil {
		t.Fatal("запоздалый результат прежнего lease был принят")
	}

	var oldVersion string
	if err := db.QueryRow(`SELECT version::text FROM notify_service.push_device_installations WHERE installation_id = $1`, installationID).Scan(&oldVersion); err != nil {
		t.Fatalf("load old address version: %v", err)
	}
	newVersion := "00000000-0000-4000-8003-000000000031"
	if _, err := db.Exec(`UPDATE notify_service.push_device_installations SET version = $2::uuid WHERE installation_id = $1`, installationID, newVersion); err != nil {
		t.Fatalf("rotate address version: %v", err)
	}
	deviceRegistry, err := pushdevices.NewRegistry(db, pushdevices.CryptoConfig{
		EncryptionKey:           bytesForReminderPush(51, 32),
		EncryptionKeyID:         "test-key",
		TokenFingerprintKey:     bytesForReminderPush(52, 32),
		OperationFingerprintKey: bytesForReminderPush(53, 32),
		AllowedScopes:           []pushdevices.ProviderScope{{Project: "project", Environment: "test"}},
	})
	if err != nil {
		t.Fatalf("NewRegistry(): %v", err)
	}
	invalidateCalls := 0
	if err := store.FinalizeInvalidPushAddress(context.Background(), *first, oldVersion, recoveredAt.Add(time.Second), ErrorCodePushAddressInvalid, fixedClock{now: recoveredAt}, func(ctx context.Context, tx *sql.Tx, installation, binding string, user uint64, version string) (bool, error) {
		invalidateCalls++
		return deviceRegistry.InvalidateAddressTx(ctx, tx, installation, binding, user, version)
	}); err != nil {
		t.Fatalf("FinalizeInvalidPushAddress(lost lease): %v", err)
	}
	if invalidateCalls != 0 {
		t.Fatal("запоздалый lease выполнил инвалидизацию адреса")
	}
	if err := store.FinalizeInvalidPushAddress(context.Background(), *recovered, oldVersion, recoveredAt.Add(time.Second), ErrorCodePushAddressInvalid, fixedClock{now: recoveredAt}, deviceRegistry.InvalidateAddressTx); err != nil {
		t.Fatalf("FinalizeInvalidPushAddress(stale address): %v", err)
	}
	var state, persistedVersion string
	if err := db.QueryRow(`
		SELECT target.state, device.version::text
		FROM notify_service.notification_delivery_targets target
		JOIN notify_service.push_device_installations device ON device.installation_id = target.installation_id
		WHERE target.id = $1`, recovered.ID).Scan(&state, &persistedVersion); err != nil {
		t.Fatalf("load target after stale invalidation: %v", err)
	}
	if state != DeliveryStateRetryWait || persistedVersion != newVersion {
		t.Fatalf("stale invalidation result = state:%q version:%q, want retry_wait/%q", state, persistedVersion, newVersion)
	}
}

func TestStorePostgresPushDispatcherSuppressesStaleAndExpiredTargets(t *testing.T) {
	t.Run("отменённая ревизия", func(t *testing.T) {
		db := requireReminderPostgres(t)
		now := time.Date(2036, 9, 2, 16, 0, 0, 0, time.UTC)
		store, registry, source, eventID, installationID := materializeReminderPushTarget(t, db, now, 996, 41)
		if _, err := store.ApplySourceEvents(context.Background(), source, []ReminderIntent{validReminderIntent(2, eventID, OperationScheduleCancel, nil, nil, now.Add(time.Second))}, now.Add(time.Second)); err != nil {
			t.Fatalf("cancel reminder schedule: %v", err)
		}
		calls := 0
		pushChannel, err := NewPushChannel(reminderPushSender(func(context.Context, PushMessage) (DeliveryResult, error) {
			calls++
			return DeliveryResult{}, nil
		}))
		if err != nil {
			t.Fatalf("NewPushChannel(): %v", err)
		}
		registry, err = NewChannelRegistry(InAppChannel{}, pushChannel)
		if err != nil {
			t.Fatalf("NewChannelRegistry(): %v", err)
		}
		store = NewStore(db, registry)
		dispatcher := newReminderPushDispatcher(t, store, registry, now.Add(time.Second), func(context.Context, string, string, uint64) (PushAddress, bool, error) {
			return PushAddress{Version: loadReminderPushVersion(t, db, installationID)}, true, nil
		})
		if processed, err := dispatcher.ProcessNext(context.Background()); !processed || err != nil {
			t.Fatalf("ProcessNext(cancelled) = processed:%t error:%v", processed, err)
		}
		if calls != 0 {
			t.Fatalf("sender called %d times for cancelled schedule", calls)
		}
		assertReminderPushTargetStates(t, db, eventID, map[string]string{installationID: DeliveryStateTerminalFailed})
	})

	t.Run("перенесённая ревизия", func(t *testing.T) {
		db := requireReminderPostgres(t)
		now := time.Date(2036, 9, 2, 16, 30, 0, 0, time.UTC)
		store, registry, source, eventID, installationID := materializeReminderPushTarget(t, db, now, 998, 43)
		movedStart := now.Add(2 * time.Hour)
		if _, err := store.ApplySourceEvents(context.Background(), source, []ReminderIntent{validReminderIntent(2, eventID, OperationScheduleUpsert, reminderTimePointer(movedStart), []int{60}, now.Add(time.Second))}, now.Add(time.Second)); err != nil {
			t.Fatalf("reschedule reminder: %v", err)
		}
		calls := 0
		pushChannel, err := NewPushChannel(reminderPushSender(func(context.Context, PushMessage) (DeliveryResult, error) {
			calls++
			return DeliveryResult{}, nil
		}))
		if err != nil {
			t.Fatalf("NewPushChannel(): %v", err)
		}
		registry, err = NewChannelRegistry(InAppChannel{}, pushChannel)
		if err != nil {
			t.Fatalf("NewChannelRegistry(): %v", err)
		}
		store = NewStore(db, registry)
		dispatcher := newReminderPushDispatcher(t, store, registry, now.Add(time.Second), func(context.Context, string, string, uint64) (PushAddress, bool, error) {
			return PushAddress{Version: loadReminderPushVersion(t, db, installationID)}, true, nil
		})
		if processed, err := dispatcher.ProcessNext(context.Background()); !processed || err != nil {
			t.Fatalf("ProcessNext(rescheduled) = processed:%t error:%v", processed, err)
		}
		if calls != 0 {
			t.Fatalf("sender called %d times for obsolete schedule", calls)
		}
		assertReminderPushTargetStates(t, db, eventID, map[string]string{installationID: DeliveryStateTerminalFailed})
	})

	t.Run("точная граница допустимой отправки", func(t *testing.T) {
		db := requireReminderPostgres(t)
		now := time.Date(2036, 9, 2, 17, 0, 0, 0, time.UTC)
		store, registry, _, eventID, installationID := materializeReminderPushTarget(t, db, now, 997, 42)
		var sendUntil time.Time
		if err := db.QueryRow(`
			SELECT target.send_until
			FROM notify_service.notification_delivery_targets target
			JOIN notify_service.notifications notification ON notification.id = target.notification_id
			WHERE notification.resource_id = $1 AND target.channel_code = $2`, int64(eventID), ChannelCodePush).Scan(&sendUntil); err != nil {
			t.Fatalf("load push deadline: %v", err)
		}
		calls := 0
		pushChannel, err := NewPushChannel(reminderPushSender(func(context.Context, PushMessage) (DeliveryResult, error) {
			calls++
			return DeliveryResult{}, nil
		}))
		if err != nil {
			t.Fatalf("NewPushChannel(): %v", err)
		}
		registry, err = NewChannelRegistry(InAppChannel{}, pushChannel)
		if err != nil {
			t.Fatalf("NewChannelRegistry(): %v", err)
		}
		store = NewStore(db, registry)
		dispatcher := newReminderPushDispatcher(t, store, registry, sendUntil, func(context.Context, string, string, uint64) (PushAddress, bool, error) {
			return PushAddress{Version: loadReminderPushVersion(t, db, installationID)}, true, nil
		})
		if processed, err := dispatcher.ProcessNext(context.Background()); !processed || err != nil {
			t.Fatalf("ProcessNext(expired) = processed:%t error:%v", processed, err)
		}
		if calls != 0 {
			t.Fatalf("sender called %d times at send_until", calls)
		}
		assertReminderPushTargetStates(t, db, eventID, map[string]string{installationID: DeliveryStateTerminalFailed})
	})
}

func materializeReminderPushTarget(t *testing.T, db *sql.DB, now time.Time, userID uint64, seed byte) (*Store, *ChannelRegistry, string, uint64, string) {
	t.Helper()
	source := uniqueReminderSource(t)
	eventID := uniqueReminderEventID()
	cleanupReminderFixture(t, db, source, eventID)
	installationID := seedReminderPushBinding(t, db, userID, seed)
	registry := mustReminderRegistry(t)
	store := NewStore(db, registry)
	start := now.Add(30 * time.Minute)
	if _, err := store.ApplySourceEvents(context.Background(), source, []ReminderIntent{validReminderIntent(1, eventID, OperationScheduleUpsert, reminderTimePointer(start), []int{60}, now)}, now); err != nil {
		t.Fatalf("seed reminder job: %v", err)
	}
	job, err := store.ClaimDueJob(context.Background(), now, 30*time.Second)
	if err != nil || job == nil {
		t.Fatalf("ClaimDueJob() = job:%#v error:%v", job, err)
	}
	snapshot := RecipientSnapshot{EventID: eventID, Title: "Проверка допуска", StartTime: start, ReminderOffsetMinutes: 60,
		Recipients: []Recipient{{UserID: userID, Channels: []string{ChannelCodePush}}}}
	if users, err := store.MaterializeJob(context.Background(), *job, snapshot, fixedClock{now: now}); err != nil || users != 1 {
		t.Fatalf("MaterializeJob() = users:%d error:%v", users, err)
	}
	return store, registry, source, eventID, installationID
}

func newReminderPushDispatcher(t *testing.T, store *Store, registry *ChannelRegistry, now time.Time, authorize PushAuthorizeFunc) *Dispatcher {
	t.Helper()
	dispatcher, err := NewDispatcherWithPush(discardReminderLogger(), store, registry, fixedClock{now: now}, RealDelaySource{}, ExponentialBackoff{Min: time.Second, Max: time.Minute}, 30*time.Second, time.Hour, PushDispatchDependencies{
		Authorize:  authorize,
		Invalidate: func(context.Context, *sql.Tx, string, string, uint64, string) (bool, error) { return false, nil },
	})
	if err != nil {
		t.Fatalf("NewDispatcherWithPush(): %v", err)
	}
	return dispatcher
}

func loadReminderPushVersion(t *testing.T, db *sql.DB, installationID string) string {
	t.Helper()
	var version string
	if err := db.QueryRow(`SELECT version::text FROM notify_service.push_device_installations WHERE installation_id = $1`, installationID).Scan(&version); err != nil {
		t.Fatalf("load push address version: %v", err)
	}
	return version
}

type reminderPushSender func(context.Context, PushMessage) (DeliveryResult, error)

func (f reminderPushSender) Send(ctx context.Context, message PushMessage) (DeliveryResult, error) {
	return f(ctx, message)
}

func assertReminderPushTargetStates(t *testing.T, db *sql.DB, eventID uint64, want map[string]string) {
	t.Helper()
	rows, err := db.Query(`
		SELECT target.installation_id, target.state
		FROM notify_service.notification_delivery_targets target
		JOIN notify_service.notifications notification ON notification.id = target.notification_id
		WHERE notification.resource_id = $1 AND target.channel_code = $2`, int64(eventID), ChannelCodePush)
	if err != nil {
		t.Fatalf("load push target states: %v", err)
	}
	defer rows.Close()
	got := make(map[string]string)
	for rows.Next() {
		var installationID, state string
		if err := rows.Scan(&installationID, &state); err != nil {
			t.Fatalf("scan push target state: %v", err)
		}
		got[installationID] = state
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate push target states: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("push target states = %#v, want %#v", got, want)
	}
	for installationID, expected := range want {
		if got[installationID] != expected {
			t.Fatalf("push target %q state = %q, want %q", installationID, got[installationID], expected)
		}
	}
}

func seedReminderPushBinding(t *testing.T, db *sql.DB, userID uint64, seed byte) string {
	t.Helper()
	hash := sha256.Sum256([]byte(fmt.Sprintf("reminder-push-installation-%d-%d", userID, seed)))
	installationID := base64.RawURLEncoding.EncodeToString(hash[:])
	bindingID := fmt.Sprintf("00000000-0000-4000-8000-%012d", seed)
	version := fmt.Sprintf("00000000-0000-4000-8001-%012d", seed)
	sessionID := base64.RawURLEncoding.EncodeToString(bytesForReminderPush(seed, 18))
	if _, err := db.Exec(`
		INSERT INTO notify_service.push_device_installations (
			installation_id, state, version, user_id, session_id, binding_id, platform, provider,
			provider_project, environment, provider_token_ciphertext, provider_token_nonce,
			provider_token_key_id, token_fingerprint
		) VALUES ($1, 'active', $2::uuid, $3, $4, $5::uuid, 'android', 'fcm', 'project', 'test', $6, $7, 'test-key', $8)`,
		installationID, version, int64(userID), sessionID, bindingID,
		make([]byte, 17), make([]byte, 12), bytesForReminderPush(seed, 32)); err != nil {
		t.Fatalf("seed push binding: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM notify_service.push_device_installations WHERE installation_id = $1`, installationID)
	})
	return installationID
}

func bytesForReminderPush(seed byte, size int) []byte {
	value := make([]byte, size)
	for index := range value {
		value[index] = seed + byte(index)
	}
	return value
}
