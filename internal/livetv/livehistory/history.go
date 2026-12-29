// Package livehistory keeps a row for each live TV session once it ends, in
// tv_live_history, and reads them back for the admin insights: who watched
// which channel and programs for how long, how the server played it, why it
// transcoded, and why it failed when it did.
//
// A row is written from the session record the session store hands over as
// the session ends (livetv.LiveHistory). The record carries the newest
// playback report and the programs its player saw; the channel's name,
// number and source kind and the programs' titles are read when the row is
// written and kept in it, so a row stays readable after the channel is
// removed or a guide refresh replaces its program rows. Nothing written names
// a source, a host, or the client's address.
package livehistory

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// Outcomes of a row.
const (
	OutcomeWatched = "watched"
	OutcomeFailed  = "failed"
)

// A shared feed can end thousands of sessions together. Bound memory
// during a database outage and send each group in one round trip.
const (
	queueSize    = 4096
	batchSize    = 128
	writeTimeout = 5 * time.Second
	// retryFirst is the wait before a failed write is tried again. It doubles
	// each time, up to retryMost.
	retryFirst = 100 * time.Millisecond
	retryMost  = 5 * time.Second
)

var backlog = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "silo_tv_live_history_backlog",
	Help: "Live TV history rows waiting to be written, including the current batch.",
})

var dropped = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "silo_tv_live_history_dropped_total",
	Help: "Live TV history rows lost to a full queue, a failed write, or a shutdown deadline.",
}, []string{"reason"})

// Recorder is livetv.LiveHistory and livetv.LiveHistoryReader on PostgreSQL.
type Recorder struct {
	db       *pgxpool.Pool
	logger   *slog.Logger
	queue    chan *livetv.Session
	overflow atomic.Int64

	mu     sync.Mutex
	closed bool
	giveUp context.CancelFunc
	done   chan struct{}
}

var (
	_ livetv.LiveHistory       = (*Recorder)(nil)
	_ livetv.LiveHistoryReader = (*Recorder)(nil)
)

// New makes a recorder. Start begins writing.
func New(db *pgxpool.Pool, logger *slog.Logger) *Recorder {
	if logger == nil {
		logger = slog.Default()
	}
	return &Recorder{db: db, logger: logger.With("component", "tv"), queue: make(chan *livetv.Session, queueSize)}
}

// Record runs under the session store's lock. It never waits for the
// database or for a queue slot. Close takes the same short lock to stop
// admission before draining the queue.
func (r *Recorder) Record(session livetv.Session) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		dropped.WithLabelValues("shutdown").Inc()
		return
	}
	backlog.Inc()
	select {
	case r.queue <- &session:
	default:
		backlog.Dec()
		dropped.WithLabelValues("full").Inc()
		r.overflow.Add(1)
	}
}

// Start writes queued sessions until Close. App cancellation ends
// sessions, so writes outlive it until the shutdown deadline.
func (r *Recorder) Start(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done != nil {
		return
	}
	write, giveUp := context.WithCancel(context.WithoutCancel(ctx))
	r.giveUp = giveUp
	r.done = make(chan struct{})
	go r.run(write)
}

func (r *Recorder) run(ctx context.Context) {
	defer close(r.done)
	defer r.giveUp()
	for first := range r.queue {
		if ctx.Err() != nil {
			// Only Close can cancel this context, after closing the queue.
			n := 1 + len(r.queue)
			for range r.queue {
			}
			backlog.Sub(float64(n))
			dropped.WithLabelValues("shutdown").Add(float64(n))
			return
		}
		if n := r.overflow.Swap(0); n > 0 {
			r.logger.WarnContext(ctx, "the live TV history queue filled", "dropped", n)
		}
		// There is one reader. Take only rows already waiting so a
		// single end never waits for a batch to fill.
		rows := make([]livetv.LiveHistoryRow, min(1+len(r.queue), batchSize))
		rows[0] = RowOf(*first)
		for i := 1; i < len(rows); i++ {
			rows[i] = RowOf(*<-r.queue)
		}
		r.write(ctx, rows)
		backlog.Sub(float64(len(rows)))
	}
}

// Close drains all admitted rows unless the shutdown deadline expires.
func (r *Recorder) Close(ctx context.Context) error {
	r.Start(ctx)
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		close(r.queue)
	}
	giveUp, done := r.giveUp, r.done
	r.mu.Unlock()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		giveUp()
		return ctx.Err()
	}
}

// write stores a batch. While the database is away it keeps the batch and tries
// again until Close gives up: a server that lost it has just ended every session,
// and those rows are the ones to keep. The queue bounds what waits behind.
func (r *Recorder) write(ctx context.Context, rows []livetv.LiveHistoryRow) {
	var err error
	wait, waited := retryFirst, false
	for failures := 0; failures < 3; {
		bounded, cancel := context.WithTimeout(ctx, writeTimeout)
		err = r.insert(bounded, rows...)
		cancel()
		if err == nil {
			return
		}
		// An invalid value or constraint violation rolls back the whole
		// transaction. Isolate that row and keep its neighbors.
		if pg, ok := errors.AsType[*pgconn.PgError](err); ok && (strings.HasPrefix(pg.Code, "22") || strings.HasPrefix(pg.Code, "23")) {
			if len(rows) == 1 {
				break
			}
			mid := len(rows) / 2
			r.write(ctx, rows[:mid])
			r.write(ctx, rows[mid:])
			return
		}
		switch away := databaseAway(err); {
		case !away:
			failures++
		case !waited && ctx.Err() == nil:
			waited = true
			r.logger.WarnContext(ctx, "live TV history waits for the database", "rows", len(rows), "error", err)
		}
		select {
		case <-ctx.Done():
			dropped.WithLabelValues("shutdown").Add(float64(len(rows)))
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, retryMost)
	}
	dropped.WithLabelValues("write").Add(float64(len(rows)))
	r.logger.WarnContext(ctx, "live TV history could not be written", "dropped", len(rows), "error", err)
}

// databaseAway reports a write that failed for want of a database, and not for
// what it wrote.
func databaseAway(err error) bool {
	if pg, ok := errors.AsType[*pgconn.PgError](err); ok {
		// It is starting, stopping, or has no connection to spare.
		return strings.HasPrefix(pg.Code, "57P") || strings.HasPrefix(pg.Code, "53") || strings.HasPrefix(pg.Code, "08")
	}
	_, connecting := errors.AsType[*pgconn.ConnectError](err)
	_, network := errors.AsType[net.Error](err)
	return connecting || network || pgconn.SafeToRetry(err) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// failureEnds are the ends that are the channel or the server failing the
// viewer, not the viewer leaving: a row that ends so is a failure. An
// administrator's stop is not one: the session was watched until then.
var failureEnds = map[livetv.EndReason]bool{
	livetv.EndRefused: true, livetv.EndUnsupported: true, livetv.EndUpstreamLost: true, livetv.EndIngestEnded: true,
	livetv.EndRepeatingClip: true, livetv.EndServerStopped: true,
}

// RowOf is the history row of an ended session, before the names the
// database adds during the insert.
func RowOf(s livetv.Session) livetv.LiveHistoryRow {
	ended := s.EndedAt
	if ended.IsZero() {
		ended = time.Now()
	}
	started := s.CreatedAt
	if ended.Before(started) {
		ended = started
	}
	row := livetv.LiveHistoryRow{SessionID: s.ID, UserID: s.Viewer.Scope.UserID, ProfileID: s.Viewer.Scope.ProfileID,
		ChannelID: s.ChannelID, StartedAt: started, EndedAt: ended, EndReason: string(s.EndReason),
		Refusal: string(s.Refusal), Client: s.Viewer.Client, Outcome: OutcomeWatched, Reasons: s.Reasons(), Stalls: s.Stalls}
	// A start an administrator stopped while it waited did not fail.
	if failureEnds[s.EndReason] && s.Refusal != livetv.RefusedStopped {
		row.Outcome = OutcomeFailed
	}
	// Keep the actual expiry on the row. Both watch time and the final
	// program span use the same estimate of when the player left.
	if s.EndReason == livetv.EndExpired && !s.Watch.LastActivity.IsZero() {
		ended = minTime(ended, s.Watch.LastActivity.Add(livetv.HeartbeatInterval))
	}
	// Nobody watched while the channel was opened, nor what its player never
	// came for.
	started = ended
	if s.Seen && !s.ReadyAt.IsZero() {
		started = minTime(s.ReadyAt, ended)
	}
	row.WatchedSeconds = watched(s, started, ended)
	if p := s.Playback; p != nil {
		row.PlayMethod = string(livetv.MethodOf(p.Decision.Plan))
		row.Replanned = p.Decision.Replanned
		row.Source = p.Decision.Source
		// What the session itself saw: restarts and redials since it joined.
		row.Epochs, row.Redials = s.SinceJoin()
		if row.Redials > 0 {
			row.IngestID, row.JoinRedials = s.IngestID, s.Watch.JoinRedials
		}
		row.OutageSecs = s.OutageSinceJoin()
		row.BitrateKbps = int(cmp.Or(p.Stats.OutputBitrate, p.Health.InputBitrate) / 1000)
	}
	row.Programs = programsOf(s.Watch, started, ended)
	return row
}

// watched is the session's time on air from started less its pauses.
func watched(s livetv.Session, started, end time.Time) float64 {
	paused := s.Watch.Paused
	if s.Paused && !s.Watch.LastBeat.IsZero() && end.After(s.Watch.LastBeat) {
		paused += end.Sub(s.Watch.LastBeat)
	}
	return max(end.Sub(started)-paused, 0).Seconds()
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// programsOf is how long the session had each program on air.
func programsOf(w livetv.WatchLog, started, ended time.Time) []livetv.LiveHistoryProgram {
	out := make([]livetv.LiveHistoryProgram, 0, len(w.Programs))
	for i, span := range w.Programs {
		if span.ProgramID == "" {
			continue // a gap in the guide ends the previous program
		}
		from := span.From
		if from.Before(started) {
			from = started
		}
		until := ended
		if i+1 < len(w.Programs) {
			until = minTime(ended, w.Programs[i+1].From)
		}
		out = append(out, livetv.LiveHistoryProgram{ProgramID: span.ProgramID, From: from, Seconds: max(until.Sub(from), 0).Seconds()})
	}
	return out
}

// jsonOf encodes what a row keeps; the types are plain, so it does not fail,
// and a failure would write the empty value rather than lose the row.
func jsonOf(v any, empty string) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte(empty)
	}
	return b
}

// reasonJSON is a reason as a row keeps it.
type reasonJSON struct {
	Code  string     `json:"code"`
	Value string     `json:"value,omitempty"`
	Since *time.Time `json:"since,omitempty"`
}

type programJSON struct {
	ProgramID string    `json:"program_id"`
	Title     string    `json:"title"`
	From      time.Time `json:"from"`
	Seconds   float64   `json:"seconds"`
}

type replanJSON struct {
	From   string    `json:"from"`
	Reason string    `json:"reason"`
	Value  string    `json:"value,omitempty"`
	At     time.Time `json:"at"`
}

// sourceJSON is what a row keeps of the stream: its facts, never where it
// came from.
type sourceJSON struct {
	Input           string  `json:"input,omitempty"`
	VideoCodec      string  `json:"video_codec,omitempty"`
	VideoProfile    string  `json:"video_profile,omitempty"`
	VideoLevel      int     `json:"video_level,omitempty"`
	Width           int     `json:"width,omitempty"`
	Height          int     `json:"height,omitempty"`
	FrameRate       float64 `json:"frame_rate,omitempty"`
	Interlaced      bool    `json:"interlaced,omitempty"`
	BitDepth        int     `json:"bit_depth,omitempty"`
	Chroma          string  `json:"chroma,omitempty"`
	DynamicRange    string  `json:"dynamic_range,omitempty"`
	AudioCodec      string  `json:"audio_codec,omitempty"`
	AudioProfile    string  `json:"audio_profile,omitempty"`
	AudioChannels   int     `json:"audio_channels,omitempty"`
	AudioSampleRate int     `json:"audio_sample_rate,omitempty"`
}

func encodeReasons(reasons []livetv.PlanReason) []byte {
	out := make([]reasonJSON, 0, len(reasons))
	for _, r := range reasons {
		j := reasonJSON{Code: string(r.Code), Value: r.Value}
		if !r.Since.IsZero() {
			since := r.Since.UTC()
			j.Since = &since
		}
		out = append(out, j)
	}
	return jsonOf(out, "[]")
}

func decodeReasons(b []byte) []livetv.PlanReason {
	var in []reasonJSON
	_ = json.Unmarshal(b, &in)
	out := make([]livetv.PlanReason, 0, len(in))
	for _, r := range in {
		reason := livetv.PlanReason{Code: livetv.PlanReasonCode(r.Code), Value: r.Value}
		if r.Since != nil {
			reason.Since = *r.Since
		}
		out = append(out, reason)
	}
	return out
}

func encodePrograms(programs []livetv.LiveHistoryProgram) []byte {
	out := make([]programJSON, 0, len(programs))
	for _, p := range programs {
		out = append(out, programJSON{ProgramID: p.ProgramID, Title: p.Title, From: p.From.UTC(), Seconds: p.Seconds})
	}
	return jsonOf(out, "[]")
}

func decodePrograms(b []byte) []livetv.LiveHistoryProgram {
	var in []programJSON
	_ = json.Unmarshal(b, &in)
	out := make([]livetv.LiveHistoryProgram, 0, len(in))
	for _, p := range in {
		out = append(out, livetv.LiveHistoryProgram{ProgramID: p.ProgramID, Title: p.Title, From: p.From, Seconds: p.Seconds})
	}
	return out
}

func encodeSource(s livetv.StreamInfo) []byte {
	return jsonOf(sourceJSON{Input: s.Input, VideoCodec: s.VideoCodec, VideoProfile: s.VideoProfile, VideoLevel: s.VideoLevel,
		Width: s.Width, Height: s.Height, FrameRate: s.FrameRate, Interlaced: s.Interlaced, BitDepth: s.BitDepth, Chroma: string(s.Chroma),
		DynamicRange: s.DynamicRange, AudioCodec: s.AudioCodec, AudioProfile: s.AudioProfile, AudioChannels: s.AudioChannels, AudioSampleRate: s.AudioSampleRate}, "{}")
}

func decodeSource(b []byte) livetv.StreamInfo {
	var j sourceJSON
	_ = json.Unmarshal(b, &j)
	return livetv.StreamInfo{Input: j.Input, VideoCodec: j.VideoCodec, VideoProfile: j.VideoProfile, VideoLevel: j.VideoLevel,
		Width: j.Width, Height: j.Height, FrameRate: j.FrameRate, Interlaced: j.Interlaced, BitDepth: j.BitDepth, Chroma: livetv.ChromaFormat(j.Chroma),
		DynamicRange: j.DynamicRange, AudioCodec: j.AudioCodec, AudioProfile: j.AudioProfile, AudioChannels: j.AudioChannels, AudioSampleRate: j.AudioSampleRate}
}

func encodeReplan(r *livetv.Replan) []byte {
	if r == nil {
		return nil
	}
	return jsonOf(replanJSON{From: string(r.From), Reason: string(r.Reason), Value: r.Value, At: r.At.UTC()}, "null")
}

func decodeReplan(b []byte) *livetv.Replan {
	if len(b) == 0 {
		return nil
	}
	var j replanJSON
	if json.Unmarshal(b, &j) != nil {
		return nil
	}
	return &livetv.Replan{From: livetv.PlayMethod(j.From), Reason: livetv.PlanReasonCode(j.Reason), Value: j.Value, At: j.At}
}

// insert sends the rows in one implicit transaction. The session id
// makes retry safe even if a commit succeeded and its reply was lost.
// Select the profile with a key share lock so an overlapping delete
// either removes the new row too or makes the profile disappear first.
func (r *Recorder) insert(ctx context.Context, rows ...livetv.LiveHistoryRow) error {
	if r.db == nil {
		return livetv.ErrNotAvailable
	}
	var batch pgx.Batch
	for _, row := range rows {
		var stallCount, stalledMS *int64
		if s := row.Stalls; s != nil {
			stallCount, stalledMS = new(int64(s.Count)), new(s.Time.Milliseconds())
		}
		batch.Queue(`
			INSERT INTO tv_live_history (session_id, user_id, profile_id, profile_name, channel_id, channel_name, channel_number,
				source_kind, programs, started_at, ended_at, watched_seconds, outcome, end_reason, refusal, play_method, reasons,
				replanned, source_facts, client_name, client_version, device_id, device_platform, epochs, redials, outage_seconds,
				bitrate_kbps, reason_codes, stall_count, stalled_ms, ingest_id, join_redials)
			SELECT $1, p.user_id, p.id, p.name, $4::text, COALESCE(c.name, ''), COALESCE(c.number, ''), COALESCE(s.kind, ''),
				COALESCE((
					SELECT jsonb_agg(span || jsonb_build_object('title', COALESCE(e.title, '')) ORDER BY ord)
					FROM jsonb_array_elements($5::jsonb) WITH ORDINALITY AS spans(span, ord)
					LEFT JOIN tv_epg_programs e ON e.id = span->>'program_id'
				), '[]'::jsonb),
				$6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26,
				NULLIF($27, ''), $28
			FROM user_profiles p
			LEFT JOIN tv_channels c ON c.id = $4::text
			LEFT JOIN tv_sources s ON s.id = c.source_id
			WHERE p.user_id = $2 AND p.id = $3
			FOR KEY SHARE OF p
			ON CONFLICT (session_id) DO NOTHING`,
			row.SessionID, row.UserID, row.ProfileID, row.ChannelID, encodePrograms(row.Programs),
			row.StartedAt, row.EndedAt, row.WatchedSeconds, row.Outcome, row.EndReason, row.Refusal, row.PlayMethod,
			encodeReasons(row.Reasons), encodeReplan(row.Replanned), encodeSource(row.Source), clamp(row.Client.Name),
			clamp(row.Client.Version), clamp(row.Client.DeviceID), clamp(row.Client.DevicePlatform), row.Epochs,
			row.Redials, row.OutageSecs, row.BitrateKbps, reasonCodes(row.Reasons), stallCount, stalledMS,
			row.IngestID, row.JoinRedials)
	}
	return r.db.SendBatch(ctx, &batch).Close()
}

// reasonCodes are the reasons' keys (livetv.ReasonKey), each once: a code,
// or a code with the value that says the stream did not tell.
func reasonCodes(reasons []livetv.PlanReason) []string {
	codes := make([]string, 0, len(reasons))
	for _, r := range reasons {
		if key := livetv.ReasonKey(r); !slices.Contains(codes, key) {
			codes = append(codes, key)
		}
	}
	return codes
}

// clamp bounds a label the client declared.
func clamp(s string) string {
	const maxLabel = 128
	if len(s) > maxLabel {
		s = s[:maxLabel]
	}
	return strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), "")
}
