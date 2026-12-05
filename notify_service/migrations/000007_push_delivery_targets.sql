ALTER TABLE notify_service.notification_delivery_targets
    ADD COLUMN IF NOT EXISTS installation_id VARCHAR(43) NULL,
    ADD COLUMN IF NOT EXISTS binding_id UUID NULL,
    ADD COLUMN IF NOT EXISTS send_until TIMESTAMPTZ NULL;

ALTER TABLE notify_service.notification_delivery_targets
    DROP CONSTRAINT IF EXISTS notification_delivery_targets_unique_channel;

ALTER TABLE notify_service.notification_delivery_targets
    ADD CONSTRAINT notification_delivery_targets_device_fields_check CHECK (
        (
            channel_code = 'push'
            AND installation_id IS NOT NULL
            AND installation_id ~ '^[A-Za-z0-9_-]{42}[AEIMQUYcgkosw048]$'
            AND binding_id IS NOT NULL
            AND send_until IS NOT NULL
        )
        OR (
            channel_code <> 'push'
            AND installation_id IS NULL
            AND binding_id IS NULL
            AND send_until IS NULL
        )
    );

CREATE UNIQUE INDEX IF NOT EXISTS notification_delivery_targets_unique_channel
    ON notify_service.notification_delivery_targets (notification_id, channel_code)
    WHERE installation_id IS NULL;

CREATE UNIQUE INDEX IF NOT EXISTS notification_delivery_targets_unique_device_channel
    ON notify_service.notification_delivery_targets (
        notification_id,
        channel_code,
        installation_id,
        binding_id
    )
    WHERE installation_id IS NOT NULL;
