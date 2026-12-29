package reminders

import (
	"context"
	"testing"
	"time"

	"notify_service/internal/pushdevices"
)

func TestPushPostgresRechecksBindingAndDeadlineAfterClaim(t *testing.T) {
	for _, scenario := range []string{"detach", "switch", "session-outage", "disabled"} {
		t.Run(scenario, func(t *testing.T) {
			db := requireReminderPostgres(t)
			ctx := context.Background()
			now := time.Date(2036, 10, 1, 13, 0, 0, 0, time.UTC)
			const user = 1102
			disabled, _, _, eventID, id := materializeReminderPushTarget(t, db, now, user, 75)
			devices, err := pushdevices.NewRegistry(db, pushdevices.CryptoConfig{
				EncryptionKey: bytesForReminderPush(51, 32), EncryptionKeyID: "test-key",
				TokenFingerprintKey: bytesForReminderPush(52, 32), OperationFingerprintKey: bytesForReminderPush(53, 32),
				AllowedScopes: []pushdevices.ProviderScope{{Project: "project", Environment: "test"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			bindings, err := devices.ListActiveBindings(ctx, user)
			if err != nil || len(bindings) != 1 {
				t.Fatalf("ожидалась одна привязка: %v", err)
			}
			binding := bindings[0]
			channel, err := NewPushChannel(reminderPushSender(func(context.Context, PushMessage) (DeliveryResult, error) {
				t.Fatal("запрещённая отправка после смены привязки или истечения окна")
				return DeliveryResult{}, nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			registry, err := NewChannelRegistry(InAppChannel{}, channel)
			if err != nil {
				t.Fatal(err)
			}
			store := NewStore(db, registry)
			checks := 0
			authorize := func(ctx context.Context, installation, generation string, owner uint64) (PushAddress, bool, error) {
				checks++
				if installation != id || generation != binding.BindingID || owner != user {
					t.Fatal("неверная привязка")
				}
				// Между чтением адреса и последней проверкой перед отправкой меняется состояние реестра.
				switch scenario {
				case "detach":
					if applied, err := devices.DetachIfCurrent(ctx, binding); err != nil || !applied {
						t.Fatalf("отвязка: %v", err)
					}
				case "switch":
					if _, err := db.ExecContext(ctx, `UPDATE notify_service.push_device_installations
       SET user_id=user_id+1, binding_id=gen_random_uuid(), version=gen_random_uuid()
       WHERE installation_id=$1`, id); err != nil {
						t.Fatal(err)
					}
				case "session-outage":
					if checks == 1 {
						return PushAddress{}, false, context.DeadlineExceeded
					}
				}
				return PushAddress{Version: binding.Version}, true, nil
			}
			process := func(at time.Time) {
				t.Helper()
				worker := newReminderPushDispatcher(t, store, registry, at, authorize)
				if ok, err := worker.ProcessNext(ctx); !ok || err != nil {
					t.Fatalf("обработка цели: %t, %v", ok, err)
				}
			}
			expectedChecks := 1
			switch scenario {
			case "session-outage":
				process(now)
				assertReminderPushTargetStates(t, db, eventID, map[string]string{id: DeliveryStateRetryWait})
				process(now.Add(time.Hour))
			case "disabled":
				if target, err := disabled.ClaimDeliveryTarget(ctx, now, time.Minute); err != nil || target != nil {
					t.Fatalf("отправка отключена: %v, %v", target, err)
				}
				expectedChecks = 0
				process(now.Add(time.Hour))
			default:
				process(now)
			}
			if checks != expectedChecks {
				t.Fatalf("проверок сессии %d, ожидалось %d", checks, expectedChecks)
			}
			assertReminderPushTargetStates(t, db, eventID, map[string]string{id: DeliveryStateTerminalFailed})
		})
	}
}
