package noderouting

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

const (
	reasonSelected = "selected"
	reasonFallback = "fallback"
)

var routingDecisions = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "silo_playback_routing_decisions_total",
	Help: "Playback route decisions by workload, selected topology, and outcome.",
}, []string{"workload", "execution", "egress", "outcome", "reason"})

// InitDecisionMetrics exports every decision label set at 0. A series
// created by its first observation starts at 1, so rate() and increase()
// would miss that decision after every restart. Only the API process
// resolves routes, so only it calls this; nodes never export the zeros.
func InitDecisionMetrics() {
	failures := []Decision{
		{Outcome: OutcomePolicyUnsatisfied},
		{Outcome: OutcomeCapacityUnavailable},
		{Outcome: OutcomeCapacityUnavailable, Rejected: []Rejection{{Reason: RejectionClientUnsupported}}},
	}
	for _, workload := range []Workload{WorkloadDirectPlay, WorkloadRemux, WorkloadVideoTranscode} {
		for _, delivery := range []Delivery{DeliveryDirect, DeliveryProgressiveRemux, DeliveryHLSRemux, DeliveryHLSVideo} {
			if validateRequest(Request{Workload: workload, Delivery: delivery}) != nil {
				continue
			}
			for _, shape := range legalShapes(workload, delivery) {
				for _, fallback := range []bool{false, true} {
					routingDecisions.WithLabelValues(decisionLabels(workload, Decision{Shape: shape, Outcome: OutcomeSelected, Fallback: fallback})...)
				}
			}
		}
		for _, failure := range failures {
			routingDecisions.WithLabelValues(decisionLabels(workload, failure)...)
		}
	}
}

func observeDecision(workload Workload, decision Decision) {
	routingDecisions.WithLabelValues(decisionLabels(workload, decision)...).Inc()
}

// decisionLabels returns the workload, execution, egress, outcome, and reason
// label values for a decision.
func decisionLabels(workload Workload, decision Decision) []string {
	execution := "none"
	egress := "none"
	if decision.Selected() {
		execution = string(decision.Shape.Execution)
		egress = string(decision.Shape.Egress)
	}
	return []string{string(workload), execution, egress, string(decision.Outcome), decisionReason(decision)}
}

func decisionReason(decision Decision) string {
	if decision.Selected() {
		if decision.Fallback {
			return reasonFallback
		}
		return reasonSelected
	}
	clientUnsupported := len(decision.Rejected) > 0
	for _, rejection := range decision.Rejected {
		if rejection.Reason != RejectionClientUnsupported {
			clientUnsupported = false
			break
		}
	}
	if clientUnsupported {
		return string(RejectionClientUnsupported)
	}
	return string(decision.Outcome)
}
