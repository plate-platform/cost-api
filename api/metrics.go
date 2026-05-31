// Process-lifetime metrics counters (plan §5.3 cost_api_*).
// Atomic counters; reset on restart. Surfaced via GET /api/v1/admin/metrics.

package api

import (
	"sync/atomic"
	"time"
)

type costAPIMetrics struct {
	startedAt            time.Time
	eventsReceived       atomic.Int64
	eventsRejected       atomic.Int64
	eventsMissingPricing atomic.Int64
}

type metricsSnapshot struct {
	EventsReceived       int64
	EventsRejected       int64
	EventsMissingPricing int64
}

func newCostAPIMetrics() *costAPIMetrics {
	return &costAPIMetrics{startedAt: time.Now().UTC()}
}

func (m *costAPIMetrics) incReceived()       { m.eventsReceived.Add(1) }
func (m *costAPIMetrics) incRejected()       { m.eventsRejected.Add(1) }
func (m *costAPIMetrics) incMissingPricing() { m.eventsMissingPricing.Add(1) }

func (m *costAPIMetrics) snapshot() metricsSnapshot {
	return metricsSnapshot{
		EventsReceived:       m.eventsReceived.Load(),
		EventsRejected:       m.eventsRejected.Load(),
		EventsMissingPricing: m.eventsMissingPricing.Load(),
	}
}
