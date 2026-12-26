package tv

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Tune outcomes, the outcome label of silo_tv_tunes_total.
const (
	TuneOutcomeOnAir       = "on_air"
	TuneOutcomeUnavailable = "unavailable"
	TuneOutcomeNotFound    = "not_found"
	TuneOutcomeError       = "error"
)

// tunes counts tune requests. kind is the channel's mode, or unknown when
// the request named no channel the profile sees. No label names a channel.
var tunes = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "silo_tv_tunes_total",
	Help: "Number of TV channel tune requests by channel kind and outcome.",
}, []string{"kind", "outcome"})

// RecordTune counts one tune request.
func RecordTune(kind, outcome string) {
	tunes.WithLabelValues(kind, outcome).Inc()
}
