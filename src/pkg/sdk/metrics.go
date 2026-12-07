package sdk

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Reasons a dispatched message is acked without being delivered: the reason
// label of vrsky_messages_dropped_total. A fixed set, never error text, so the
// label stays bounded.
const (
	// dropPermanent: Deliver, Evaluate or Convert returned sdk.Permanent.
	dropPermanent = "permanent"
	// dropUnparseable: the message is not an envelope at all.
	dropUnparseable = "unparseable_envelope"
)

// droppedCount counts messages the runner acked without delivering them,
// next to vrsky_dlq_messages_total from pkg/messaging; both are on the
// default registry every worker serves on /metrics (#825). A dropped message
// is gone: it is not in the DLQ and there is no replay. connector is the
// worker's name (its durable, e.g. http-producer).
var droppedCount = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Name: "vrsky_messages_dropped_total",
		Help: "Messages acked without being delivered and not kept in the dead-letter queue: sdk.Permanent errors and unparseable envelopes.",
	},
	[]string{"connector", "reason"},
)
