package reminders

import (
	"context"
	"sync/atomic"
)

// Счётчики попыток принадлежат процессу, состояние очереди общее для реплик.
type pushCounters struct {
	accepted       atomic.Uint64
	temporary      atomic.Uint64
	rejected       atomic.Uint64
	invalidAddress atomic.Uint64
}

type PushMetrics struct {
	Accepted       uint64  `json:"acceptedTotal"`
	Temporary      uint64  `json:"temporaryErrorsTotal"`
	Rejected       uint64  `json:"rejectedTotal"`
	InvalidAddress uint64  `json:"invalidAddressTotal"`
	Queued         int64   `json:"queued"`
	OldestSeconds  float64 `json:"oldestQueuedSeconds"`
	Expired        int64   `json:"expiredTargets"`
}

func (m *Manager) PushMetrics(ctx context.Context) (PushMetrics, error) {
	c := &m.dispatcher.pushCounters
	snapshot := PushMetrics{Accepted: c.accepted.Load(), Temporary: c.temporary.Load(), Rejected: c.rejected.Load(), InvalidAddress: c.invalidAddress.Load()}
	err := m.store.db.QueryRowContext(ctx, `
 WITH targets AS (
   SELECT created_at, send_until, last_error_code, state IN ('pending','processing','retry_wait') AS queued
   FROM notify_service.notification_delivery_targets WHERE channel_code = 'push'
 )
 SELECT count(*) FILTER (WHERE queued),
        greatest(0,extract(epoch FROM now() - min(created_at) FILTER (WHERE queued))),
        count(*) FILTER (WHERE (queued AND send_until <= now()) OR last_error_code = $1)
 FROM targets`, ErrorCodePushDeliveryExpired).Scan(&snapshot.Queued, &snapshot.OldestSeconds, &snapshot.Expired)
	return snapshot, err
}
