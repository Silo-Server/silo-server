package logstream

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/cache"
)

type Stream string

const (
	StreamApp   Stream = "app"
	StreamAudit Stream = "audit"
)

const (
	MessageTypeSnapshot = "snapshot"
	MessageTypeAppend   = "append"
	MessageTypeError    = "error"
)

type Message struct {
	Type       string          `json:"type"`
	Stream     Stream          `json:"stream"`
	Entry      json.RawMessage `json:"entry,omitempty"`
	Entries    json.RawMessage `json:"entries,omitempty"`
	NextCursor string          `json:"next_cursor,omitempty"`
	Code       string          `json:"code,omitempty"`
	Message    string          `json:"message,omitempty"`
}

type appendEnvelope struct {
	Source  string            `json:"source"`
	Stream  Stream            `json:"stream"`
	Entry   json.RawMessage   `json:"entry,omitempty"`
	Entries []json.RawMessage `json:"entries,omitempty"`
}

type Filter func(Message) bool

type subscriber struct {
	ch     chan Message
	filter Filter
}

// Cross-node fan-out runs on the hub's own goroutine, so a slow or unreachable
// Redis never holds up the consumers that persist log entries.
const (
	// remoteQueueSize bounds the persisted rows waiting for the event bus.
	remoteQueueSize = 1024
	// remotePublishTimeout bounds one cross-node publish.
	remotePublishTimeout = 2 * time.Second
	// remoteCloseTimeout bounds how long Close waits for the queue to empty.
	remoteCloseTimeout = 2 * time.Second
	// tailerPresenceKey holds short-TTL markers for replicas with active admin
	// live-tail WebSocket subscribers so idle clusters skip silo:logs pub/sub.
	tailerPresenceKey = "silo:logs:tailers"
	// maxRemoteBatchEntries and maxRemoteBatchBytes bound one coalesced
	// silo:logs pub/sub publish when remote tailers are active.
	maxRemoteBatchEntries = 64
	maxRemoteBatchBytes   = 64 << 10
)

// Presence timing variables (overridable in tests).
var (
	tailerPresenceTTL      = 15 * time.Second
	tailerPresenceRefresh  = 5 * time.Second
	tailerPresenceCheckTTL = time.Second
	tailerPresenceTimeout  = 250 * time.Millisecond
)

// tailerTouchScript registers or renews this replica's active tailer marker
// using Redis server time so clock skew across replicas cannot expire markers early.
var tailerTouchScript = redis.NewScript(`
local t = redis.call('TIME')
local now = t[1] * 1000 + math.floor(t[2] / 1000)
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now)
redis.call('ZADD', KEYS[1], now + tonumber(ARGV[2]), ARGV[1])
redis.call('PEXPIRE', KEYS[1], tonumber(ARGV[2]) * 2)
return 1
`)

// tailerActiveScript reports whether any replica other than ARGV[1] has a live
// admin log tailer marker. Read-only so publishers do not amplify Redis writes.
var tailerActiveScript = redis.NewScript(`
local t = redis.call('TIME')
local now = t[1] * 1000 + math.floor(t[2] / 1000)
local members = redis.call('ZRANGEBYSCORE', KEYS[1], now, '+inf', 'LIMIT', 0, 2)
for _, m in ipairs(members) do
  if m ~= ARGV[1] then return 1 end
end
return 0
`)

// Reasons a persisted row did not reach other nodes' live tails.
const (
	tailDropQueueFull     = "queue_full"
	tailDropPublishFailed = "publish_failed"
)

var tailDropped = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "silo_log_tail_publish_dropped_total",
	Help: "Persisted log rows this node did not send to other nodes' admin live tails, by reason. The rows are in Postgres.",
}, []string{"stream", "reason"})

type remoteAppend struct {
	stream Stream
	raw    json.RawMessage
}

type Hub struct {
	mu          sync.RWMutex
	subscribers map[*subscriber]struct{}
	sourceID    string
	eventBus    cache.EventBus

	// Optional Redis client for gating silo:logs publishes on active admin
	// tailers; nil fails open (always publishes).
	presenceClient *redis.Client
	presenceID     string
	presenceOpMu   sync.Mutex // serializes Redis ZADD/ZREM presence operations
	presenceMu     sync.Mutex
	presenceStop   chan struct{}
	presenceDone   chan struct{}
	presenceClosed bool

	// Cross-node publishing; nil without an event bus.
	remote     chan remoteAppend
	remoteStop chan struct{}
	remoteDone chan struct{}
	closeOnce  sync.Once
}

// NewHub returns a hub for this node. With an event bus it starts the
// goroutine that publishes this node's rows to other nodes; Close stops it.
func NewHub(sourceID string, eventBus cache.EventBus) *Hub {
	h := &Hub{
		subscribers: make(map[*subscriber]struct{}),
		sourceID:    sourceID,
		eventBus:    eventBus,
		presenceID:  sourceID + ":" + uuid.NewString(),
	}
	if provider, ok := eventBus.(interface{ RedisClient() *redis.Client }); ok {
		h.presenceClient = provider.RedisClient()
	}
	if eventBus != nil {
		h.remote = make(chan remoteAppend, remoteQueueSize)
		h.remoteStop = make(chan struct{})
		h.remoteDone = make(chan struct{})
		go h.runRemote()
	}
	return h
}

// Close sends the rows already queued for other nodes, waiting at most
// remoteCloseTimeout, and stops cross-node publishing. Call it after the last
// PublishAppends that should reach other nodes and before the event bus
// closes. Local fan-out keeps working.
func (h *Hub) Close() {
	if h == nil {
		return
	}
	h.closeOnce.Do(func() {
		h.presenceMu.Lock()
		h.presenceClosed = true
		stop, done := h.presenceStop, h.presenceDone
		h.presenceStop, h.presenceDone = nil, nil
		h.presenceMu.Unlock()
		if stop != nil {
			close(stop)
			<-done
		}
		if h.remote != nil {
			close(h.remoteStop)
		}
	})
	if h.remote == nil {
		return
	}
	select {
	case <-h.remoteDone:
	case <-time.After(remoteCloseTimeout):
	}
}

func (h *Hub) Start(ctx context.Context) error {
	if h == nil || h.eventBus == nil || ctx == nil {
		return nil
	}
	return h.eventBus.Subscribe(ctx, cache.ChannelLogs, h.handleEventBusMessage)
}

func (h *Hub) Subscribe(filter Filter) (<-chan Message, func()) {
	sub := &subscriber{
		ch:     make(chan Message, 64),
		filter: filter,
	}
	h.mu.Lock()
	h.subscribers[sub] = struct{}{}
	h.mu.Unlock()
	h.syncPresence(true)

	return sub.ch, func() {
		h.mu.Lock()
		if _, ok := h.subscribers[sub]; ok {
			delete(h.subscribers, sub)
			close(sub.ch)
		}
		h.mu.Unlock()
		h.syncPresence(false)
	}
}

func (h *Hub) syncPresence(waitInitial bool) {
	if h.presenceClient == nil {
		return
	}
	h.presenceMu.Lock()
	h.mu.RLock()
	wantActive := len(h.subscribers) > 0 && !h.presenceClosed
	h.mu.RUnlock()
	if wantActive {
		if h.presenceStop == nil {
			stop := make(chan struct{})
			done := make(chan struct{})
			h.presenceStop = stop
			h.presenceDone = done
			h.presenceMu.Unlock()
			if waitInitial {
				h.touchTailerPresence()
			}
			go h.runPresenceRefresh(stop, done)
			return
		}
		h.presenceMu.Unlock()
		return
	}
	stop, done := h.presenceStop, h.presenceDone
	h.presenceStop, h.presenceDone = nil, nil
	h.presenceMu.Unlock()
	if stop != nil {
		close(stop)
		<-done
	}
}

func (h *Hub) runPresenceRefresh(stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(tailerPresenceRefresh)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			h.removeTailerPresence()
			return
		case <-ticker.C:
			h.touchTailerPresence()
		}
	}
}

func (h *Hub) hasActivePresenceTarget() bool {
	h.presenceMu.Lock()
	closed := h.presenceClosed
	h.presenceMu.Unlock()
	if closed {
		return false
	}
	h.mu.RLock()
	active := len(h.subscribers) > 0
	h.mu.RUnlock()
	return active
}

func (h *Hub) touchTailerPresence() {
	h.presenceOpMu.Lock()
	defer h.presenceOpMu.Unlock()
	if !h.hasActivePresenceTarget() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), tailerPresenceTimeout)
	defer cancel()
	_ = tailerTouchScript.Run(ctx, h.presenceClient, []string{tailerPresenceKey}, h.presenceID, tailerPresenceTTL.Milliseconds()).Err()
}

func (h *Hub) removeTailerPresence() {
	h.presenceOpMu.Lock()
	defer h.presenceOpMu.Unlock()
	if h.hasActivePresenceTarget() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), tailerPresenceTimeout)
	defer cancel()
	_ = h.presenceClient.ZRem(ctx, tailerPresenceKey, h.presenceID).Err()
}

// PublishAppends fans out a batch of freshly persisted entries. Local
// subscribers receive them before it returns. Other nodes receive them through
// a bounded queue that the hub publishes from its own goroutine, so PublishAppends
// never waits on the event bus; a full queue drops rows and counts them in
// silo_log_tail_publish_dropped_total. It returns how many entries could not be
// encoded and the last such error.
func PublishAppends[T any](h *Hub, stream Stream, entries []T) (int, error) {
	failed := 0
	var lastErr error
	for i := range entries {
		if err := h.PublishAppend(stream, entries[i]); err != nil {
			failed++
			lastErr = err
		}
	}
	return failed, lastErr
}

// PublishAppend fans out one persisted entry; see PublishAppends.
func (h *Hub) PublishAppend(stream Stream, entry any) error {
	if h == nil {
		return nil
	}

	raw, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("marshal log stream entry: %w", err)
	}

	h.publishLocal(Message{
		Type:   MessageTypeAppend,
		Stream: stream,
		Entry:  raw,
	})

	if h.remote == nil {
		return nil
	}

	select {
	case h.remote <- remoteAppend{stream: stream, raw: raw}:
	default:
		tailDropped.WithLabelValues(string(stream), tailDropQueueFull).Inc()
	}
	return nil
}

// runRemote publishes queued rows to other nodes until Close. When backed by
// Redis, it gates publishes on active remote tailer presence (failing open on
// Redis errors) and coalesces queued rows of the same stream into one event.
// It logs only when publishing starts failing and when it recovers: those
// records are persisted and published themselves, so logging every failure
// would keep the queue busy with records about its own failures.
func (h *Hub) runRemote() {
	defer close(h.remoteDone)
	healthy := true
	var (
		tailersActive    bool
		tailersBatchSafe bool
		tailersCheckedAt time.Time
		pending          *remoteAppend
	)
	checkTailers := func() (active, batchSafe bool) {
		if h.presenceClient == nil {
			return true, false
		}
		now := time.Now()
		if !tailersCheckedAt.IsZero() && now.Sub(tailersCheckedAt) < tailerPresenceCheckTTL {
			return tailersActive, tailersBatchSafe
		}
		ctx, cancel := context.WithTimeout(context.Background(), tailerPresenceTimeout)
		present, err := tailerActiveScript.Run(ctx, h.presenceClient, []string{tailerPresenceKey}, h.presenceID).Int()
		cancel()
		tailersCheckedAt = now
		if err != nil {
			// Fail open on Redis check error so a transient presence failure
			// never silences live tails; send single-entry envelopes for safety.
			tailersActive, tailersBatchSafe = true, false
			return true, false
		}
		tailersActive = present == 1
		tailersBatchSafe = true
		return tailersActive, true
	}

	processOne := func(first remoteAppend, remaining *int) {
		active, batchSafe := checkTailers()
		if !active {
			return
		}
		if remaining != nil && !healthy {
			tailDropped.WithLabelValues(string(first.stream), tailDropPublishFailed).Inc()
			return
		}
		batch := make([]json.RawMessage, 1, 8)
		batch[0] = first.raw
		batchBytes := len(first.raw)
		if batchSafe {
		drain:
			for len(batch) < maxRemoteBatchEntries {
				if remaining != nil && *remaining <= 0 {
					break
				}
				select {
				case next := <-h.remote:
					if remaining != nil {
						*remaining--
					}
					if next.stream != first.stream || batchBytes+len(next.raw) > maxRemoteBatchBytes {
						pending = &next
						break drain
					}
					batch = append(batch, next.raw)
					batchBytes += len(next.raw)
				default:
					break drain
				}
			}
		}
		healthy = h.publishRemoteBatch(first.stream, batch, healthy)
	}

	for {
		if pending != nil {
			msg := *pending
			pending = nil
			processOne(msg, nil)
			continue
		}
		select {
		case msg := <-h.remote:
			processOne(msg, nil)
		case <-h.remoteStop:
			// Send what is queued now. After the first failure, count the
			// rest instead of waiting on each, so Close stays bounded.
			remaining := len(h.remote)
			for pending != nil || remaining > 0 {
				var msg remoteAppend
				if pending != nil {
					msg = *pending
					pending = nil
				} else {
					msg = <-h.remote
					remaining--
				}
				processOne(msg, &remaining)
			}
			return
		}
	}
}

func (h *Hub) publishRemoteBatch(stream Stream, entries []json.RawMessage, wasHealthy bool) bool {
	eventType := cache.EventOperationalLogAppended
	if stream == StreamAudit {
		eventType = cache.EventAuditLogAppended
	}
	env := appendEnvelope{
		Source: h.sourceID,
		Stream: stream,
	}
	if len(entries) == 1 {
		env.Entry = entries[0]
	} else {
		env.Entries = entries
	}
	payload, err := json.Marshal(env)
	if err != nil {
		tailDropped.WithLabelValues(string(stream), tailDropPublishFailed).Add(float64(len(entries)))
		return wasHealthy
	}
	ctx, cancel := context.WithTimeout(context.Background(), remotePublishTimeout)
	err = h.eventBus.Publish(ctx, cache.ChannelLogs, cache.Event{Type: eventType, Payload: string(payload)})
	cancel()
	if err != nil {
		tailDropped.WithLabelValues(string(stream), tailDropPublishFailed).Add(float64(len(entries)))
		if wasHealthy {
			slog.Warn("log stream: cross-node publish failing; other nodes' live tails miss this node's rows until it recovers",
				"component", "logstream", "error", err)
		}
		return false
	}
	if !wasHealthy {
		slog.Info("log stream: cross-node publish recovered", "component", "logstream")
	}
	return true
}

func (h *Hub) publishLocal(msg Message) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for sub := range h.subscribers {
		if sub.filter != nil && !sub.filter(msg) {
			continue
		}
		select {
		case sub.ch <- msg:
		default:
		}
	}
}

func (h *Hub) handleEventBusMessage(event cache.Event) {
	if event.Type != cache.EventOperationalLogAppended && event.Type != cache.EventAuditLogAppended {
		return
	}

	var envelope appendEnvelope
	if err := json.Unmarshal([]byte(event.Payload), &envelope); err != nil {
		return
	}
	if envelope.Source != "" && envelope.Source == h.sourceID {
		return
	}
	if len(envelope.Entry) > 0 {
		h.publishLocal(Message{
			Type:   MessageTypeAppend,
			Stream: envelope.Stream,
			Entry:  envelope.Entry,
		})
	}
	for _, entry := range envelope.Entries {
		if len(entry) == 0 {
			continue
		}
		h.publishLocal(Message{
			Type:   MessageTypeAppend,
			Stream: envelope.Stream,
			Entry:  entry,
		})
	}
}
