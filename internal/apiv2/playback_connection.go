package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/playback/connectionstore"
	"github.com/Silo-Server/silo-server/internal/streamlocation"
)

type playbackConnectionService interface {
	PlaybackConnection(context.Context, string, bool) (connectionstore.State, error)
}
type PlaybackConnectionInput struct {
	DeviceID string `header:"X-Silo-Device-Id" maxLength:"128"`
}

// PlaybackLearnedLimitResetInput names the device whose limit is reset: a
// reset without one would clear nothing and still report success.
type PlaybackLearnedLimitResetInput struct {
	DeviceID string `header:"X-Silo-Device-Id" required:"true" minLength:"1" maxLength:"128"`
}
type PlaybackLearnedLimit struct {
	Kbps       int     `json:"kbps"`
	ObservedAt Instant `json:"observed_at"`
	ExpiresAt  Instant `json:"expires_at"`
}
type PlaybackConnection struct {
	Probe          *PlaybackProbe                       `json:"probe,omitempty"`
	PlaybackSample *PlaybackSample                      `json:"playback_sample,omitempty" doc:"The best recent playback throughput on this connection, a lower bound on its speed. A Test speed result clears it."`
	AutoBudgetKbps *int                                 `json:"auto_budget_kbps,omitempty"`
	Connection     string                               `json:"connection" doc:"Which connection the readings and learned limit belong to: local, remote or provider:<name>. stream_location says which bitrate limit applies."`
	StreamLocation string                               `json:"stream_location,omitempty" enum:"local,remote" doc:"Whether the server counts this request as local or remote when it picks the account's bitrate limit. Absent on servers that predate it."`
	LearnedLimit   NullableObject[PlaybackLearnedLimit] `json:"learned_limit" doc:"The learned limit on this connection; null when there is none."`
	RetestAfter    *Instant                             `json:"retest_after,omitempty" doc:"With connection_recovery_v1: when an automatic quick speed test may next try to clear a first-strike learned_limit. Absent when there is no limit, the limit has escalated past its first strike, or it expires first."`
}

// NullableObject is an object or an explicit null. Huma cannot mark a
// referenced object nullable, so the schema inlines the object, as
// NullableLoginSession does.
type NullableObject[T any] struct{ Value *T }

func (n NullableObject[T]) MarshalJSON() ([]byte, error)  { return json.Marshal(n.Value) }
func (n *NullableObject[T]) UnmarshalJSON(b []byte) error { return json.Unmarshal(b, &n.Value) }
func (NullableObject[T]) Schema(r huma.Registry) *huma.Schema {
	s := r.Schema(reflect.TypeFor[T](), false, "")
	out := *s
	out.Nullable = true
	return &out
}

type PlaybackConnectionOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         PlaybackConnection
}
type PlaybackConnectionResetOutput struct{ Status int }

func registerPlaybackConnection(reg *Registry) {
	registerPlaybackProbeResults(reg)
	op := func(method, path, id string) Operation {
		result := Operation{Operation: humaOp(method, Prefix+"/playback/connection"+path, id, playbackTag, "Read or reset the calling device's learned connection limit."), Class: ClassProfileScoped, ServiceBacked: true, RetrySafety: RetrySafetyNonRetryable}
		if method == http.MethodGet {
			result.RetrySafety = ""
		}
		return result
	}
	Register(reg, withOrigins(op(http.MethodGet, "", "getPlaybackConnection"), grantedRefusedDeviceState), func(ctx context.Context, in *PlaybackConnectionInput) (*PlaybackConnectionOutput, error) {
		service, ok := reg.deps.Playback.(playbackConnectionService)
		if !ok {
			return nil, NewProblem(TypeCapabilityNotConfigured, "Connection observations are unavailable.")
		}
		state, err := service.PlaybackConnection(ctx, in.DeviceID, false)
		if err != nil {
			return nil, playbackProblem(err)
		}
		body := PlaybackConnection{Connection: state.Connection, StreamLocation: string(streamlocation.FromContext(ctx)), Probe: playbackProbeOf(state.Probe), PlaybackSample: playbackSampleOf(state.PlaybackSample), AutoBudgetKbps: state.AutoBudgetKbps, LearnedLimit: NullableObject[PlaybackLearnedLimit]{playbackLimitOf(state.LearnedLimit)}, RetestAfter: instantPtr(state.RetestAfter)}
		return &PlaybackConnectionOutput{CacheControl: playbackCacheControl, Body: body}, nil
	})
	Register(reg, withOrigins(op(http.MethodDelete, "/learned-limit", "resetPlaybackLearnedLimit"), grantedRefusedDeviceState), func(ctx context.Context, in *PlaybackLearnedLimitResetInput) (*PlaybackConnectionResetOutput, error) {
		service, ok := reg.deps.Playback.(playbackConnectionService)
		if !ok {
			return nil, NewProblem(TypeCapabilityNotConfigured, "Connection observations are unavailable.")
		}
		_, err := service.PlaybackConnection(ctx, in.DeviceID, true)
		if err != nil {
			return nil, playbackProblem(err)
		}
		return &PlaybackConnectionResetOutput{Status: http.StatusNoContent}, nil
	})
}

type playbackProbeResultService interface {
	ReportPlaybackProbe(ctx context.Context, device string, result connectionstore.ProbeResult, receipt string) error
}
type PlaybackProbeResultsInput struct {
	DeviceID string `header:"X-Silo-Device-Id" maxLength:"128"`
	Body     struct {
		Kbps       int    `json:"kbps" minimum:"100" maximum:"1000000" doc:"The bounds of bandwidth_estimate_kbps, so a kept reading is one a start can send."`
		Bytes      int64  `json:"bytes" minimum:"1" maximum:"1000000000"`
		DurationMS int    `json:"duration_ms" minimum:"1" maximum:"60000"`
		Transport  string `json:"transport" enum:"wifi,ethernet,cellular,other"`
		LowerBound bool   `json:"lower_bound,omitempty" doc:"The test proved only that the link carries at least kbps: a quick test that reached its target, or a rate above the bound."`
		Manual     bool   `json:"manual,omitempty" doc:"The viewer started this test with Test speed; never set for the automatic test. A manual result clears the connection's playback sample, so the reading becomes this result, and one above the device's learned limit on this connection also clears the limit, as a reset does."`
		// ConnectionReceipt is the Silo-Connection-Receipt response header of the probe bytes this result measured.
		ConnectionReceipt string `json:"connection_receipt,omitempty" maxLength:"2048" doc:"The Silo-Connection-Receipt header value of the probe response this result measured. A device enrolled for direct connections must send it: without it the result is refused with 422 (code missing), and a receipt that is not the host's for this account and device is refused with 422 (code invalid). An expired receipt, or a direct receipt of a path that has since been replaced, is accepted and the result is not kept."`
	}
}

// codeReceiptMissing is the error code of a probe result that lacks the
// connection receipt its device must send.
const codeReceiptMissing = "missing"

func registerPlaybackProbeResults(reg *Registry) {
	Register(reg, Operation{Operation: humaOp(http.MethodPost, Prefix+"/playback/bandwidth-probe/results", "reportPlaybackBandwidthProbe", playbackTag, "Store the calling device's latest measured connection speed."), Class: ClassProfileScoped, ServiceBacked: true, RetrySafety: RetrySafetyNonRetryable, Origins: grantedRefusedDeviceState}, func(ctx context.Context, in *PlaybackProbeResultsInput) (*PlaybackConnectionResetOutput, error) {
		service, ok := reg.deps.Playback.(playbackProbeResultService)
		if !ok {
			return nil, unavailable("connection observations")
		}
		err := service.ReportPlaybackProbe(ctx, in.DeviceID, connectionstore.ProbeResult{Kbps: in.Body.Kbps, Bytes: in.Body.Bytes, DurationMS: in.Body.DurationMS, Transport: in.Body.Transport, LowerBound: in.Body.LowerBound, Manual: in.Body.Manual}, in.Body.ConnectionReceipt)
		switch {
		case errors.Is(err, handlers.ErrProbeReceiptMissing):
			return nil, validationProblem(locationBody+".connection_receipt", codeReceiptMissing, "An enrolled device sends the receipt of the probe it measured.")
		case errors.Is(err, handlers.ErrProbeReceiptInvalid):
			return nil, validationProblem(locationBody+".connection_receipt", codeInvalid, "The receipt is not the probe host's for this account and device.")
		case err != nil:
			return nil, playbackProblem(err)
		}
		return &PlaybackConnectionResetOutput{Status: http.StatusNoContent}, nil
	})
}

type PlaybackProbe struct {
	Kbps       int     `json:"kbps"`
	LowerBound bool    `json:"lower_bound" doc:"The test proved only that the link carries at least kbps."`
	MeasuredAt Instant `json:"measured_at"`
	Transport  string  `json:"transport"`
}

func playbackProbeOf(p *connectionstore.Probe) *PlaybackProbe {
	if p == nil {
		return nil
	}
	return &PlaybackProbe{Kbps: p.Kbps, LowerBound: p.LowerBound, MeasuredAt: NewInstant(p.MeasuredAt), Transport: p.Transport}
}

type PlaybackSample struct {
	Kbps       int     `json:"kbps"`
	MeasuredAt Instant `json:"measured_at"`
}

func playbackSampleOf(s *connectionstore.Sample) *PlaybackSample {
	if s == nil {
		return nil
	}
	return &PlaybackSample{Kbps: s.Kbps, MeasuredAt: NewInstant(s.MeasuredAt)}
}
func playbackLimitOf(p *connectionstore.Limit) *PlaybackLearnedLimit {
	if p == nil {
		return nil
	}
	return &PlaybackLearnedLimit{Kbps: p.Kbps, ObservedAt: NewInstant(p.ObservedAt), ExpiresAt: NewInstant(p.ExpiresAt)}
}
