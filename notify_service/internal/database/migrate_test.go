package database

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestMigrationVersion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		want    int64
		wantErr bool
	}{
		{name: "000001_initial_schema.sql", want: 1},
		{name: "000042_add_jobs.sql", want: 42},
		{name: "000001.sql", wantErr: true},
		{name: "invalid.sql", wantErr: true},
		{name: "000000_invalid.sql", wantErr: true},
		{name: "-1_invalid.sql", wantErr: true},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, err := migrationVersion(test.name)
			if test.wantErr {
				if err == nil {
					t.Fatalf("migrationVersion(%q) не вернул ошибку", test.name)
				}
				return
			}
			if err != nil {
				t.Fatalf("migrationVersion(%q) завершился ошибкой: %v", test.name, err)
			}
			if got != test.want {
				t.Errorf("migrationVersion(%q) = %d, ожидалось %d", test.name, got, test.want)
			}
		})
	}
}

func TestMigratePostgresIsIdempotent(t *testing.T) {
	dsn := os.Getenv("NOTIFY_SERVICE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("NOTIFY_SERVICE_TEST_POSTGRES_DSN не задан; интеграционный тест миграций PostgreSQL пропущен")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	db, err := Open(ctx, dsn, 5*time.Second)
	if err != nil {
		t.Fatalf("не удалось открыть тестовый PostgreSQL: %v", err)
	}
	defer func() { _ = db.Close() }()

	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("первый вызов Migrate() завершился ошибкой: %v", err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("второй вызов Migrate() завершился ошибкой: %v", err)
	}

	var count int
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM notify_service.schema_migrations
		WHERE version IN (1, 2, 3, 4, 5, 6, 7)
	`).Scan(&count); err != nil {
		t.Fatalf("не удалось прочитать историю миграций: %v", err)
	}
	if count != 7 {
		t.Fatalf("число записей миграций 1–7 = %d, ожидалось 7", count)
	}

	for _, table := range []string{
		"event_lifecycle_source_cursors",
		"event_lifecycle_source_messages",
		"event_lifecycle_jobs",
		"event_reminder_source_cursors",
		"event_reminder_source_messages",
		"event_reminder_jobs",
		"notifications",
		"notification_delivery_targets",
		"event_statistics_source_cursors",
		"event_statistics_source_receipts",
		"event_statistics_jobs",
		"push_device_installations",
	} {
		var exists bool
		if err := db.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM information_schema.tables
				WHERE table_schema = 'notify_service' AND table_name = $1
			)
		`, table).Scan(&exists); err != nil {
			t.Fatalf("не удалось проверить таблицу %s: %v", table, err)
		}
		if !exists {
			t.Errorf("миграции не создали таблицу notify_service.%s", table)
		}
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var notificationID string
	if err := tx.QueryRowContext(ctx, `
		WITH fixture AS (SELECT gen_random_uuid()::text AS id)
		INSERT INTO notify_service.notifications
		    (id, user_id, kind, resource_type, resource_id, payload, reminder_offset_minutes,
		     schedule_revision, idempotency_key, created_at, updated_at)
		SELECT id, 1, 'event_reminder', 'event', 1, '{}', 60, 1, id, now(), now() FROM fixture
		RETURNING id`).Scan(&notificationID); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		channel, key, installation, constraint string
	}{
		{channel: "in_app", key: "in-app"},
		{channel: "in_app", key: "in-app-duplicate", constraint: "notification_delivery_targets_unique_channel"},
		{channel: "push", key: "push-1", installation: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"},
		{channel: "push", key: "push-2", installation: "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBA"},
		{channel: "push", key: "push-duplicate", installation: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", constraint: "notification_delivery_targets_unique_device_channel"},
		{channel: "push", key: "push-no-device", constraint: "notification_delivery_targets_device_fields_check"},
	} {
		if _, err := tx.ExecContext(ctx, "SAVEPOINT target_fixture"); err != nil {
			t.Fatal(err)
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO notify_service.notification_delivery_targets
			    (notification_id, channel_code, idempotency_key, state, next_attempt_at,
			     installation_id, binding_id, send_until, created_at, updated_at)
			VALUES ($1, $2, $3, 'pending', now(), NULLIF($4, ''),
			        CASE WHEN $4 <> '' THEN '57afdbca-ff77-4e8d-a693-166c841402f1'::uuid END,
			        CASE WHEN $4 <> '' THEN now() END, now(), now())`,
			notificationID, tc.channel, notificationID+":"+tc.key, tc.installation)
		if tc.constraint == "" {
			if err != nil {
				t.Fatalf("создание цели %s: %v", tc.key, err)
			}
		} else {
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.ConstraintName != tc.constraint {
				t.Fatalf("создание цели %s вернуло %v, ожидалось ограничение %s", tc.key, err, tc.constraint)
			}
			if _, err := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT target_fixture"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT target_fixture"); err != nil {
			t.Fatal(err)
		}
	}
}
