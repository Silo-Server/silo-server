package cache

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/netguard"
)

// ---------------------------------------------------------------------------
// Channel constants
// ---------------------------------------------------------------------------

const (
	// ChannelCatalog is the pub/sub channel for catalog events (scan_complete,
	// metadata_updated).
	ChannelCatalog = "silo:catalog"

	// ChannelAdmin is the pub/sub channel for admin events (user_disabled,
	// user_deleted, settings_changed).
	ChannelAdmin = "silo:admin"

	// ChannelPlayback is the pub/sub channel reserved for future playback
	// events.
	ChannelPlayback = "silo:playback"

	// ChannelTranscodeMove carries only transcode move requests, published by
	// the API server that relays for a proxy, to the API server that owns the
	// session. It is separate from
	// ChannelPlayback so plugin event dispatch and admin stats invalidation,
	// which react to every ChannelPlayback message, never see them.
	ChannelTranscodeMove = "silo:transcode-move"

	// ChannelLogs is the pub/sub channel for persisted operational/audit log
	// entries that should be fanned out to admin WebSocket subscribers.
	ChannelLogs = "silo:logs"

	// ChannelEvents is the pub/sub channel for passive websocket events.
	ChannelEvents = "silo:events"

	// ChannelPlaybackControl carries playback control requests between API
	// replicas and their replies (playback.ControlRelay). It is separate from
	// ChannelPlayback so plugin event consumers and cache invalidators never
	// see administrator commands.
	ChannelPlaybackControl = "silo:playback:control"

	// ChannelRemotePlayback tells the other API nodes that a viewer's Remote
	// devices changed. It names the viewer only, so a node that holds none of
	// their devices ignores it. Only a server that coordinates them subscribes,
	// and a refusal only slows delivery, so eventBusChannels leaves it out.
	ChannelRemotePlayback = "silo:playback:remote"
)

// ---------------------------------------------------------------------------
// Event type constants
// ---------------------------------------------------------------------------

const (
	EventScanComplete                = "scan_complete"
	EventMetadataUpdated             = "metadata_updated"
	EventAdminStatsInvalidated       = "admin_stats_invalidated"
	EventPlaybackSessionsChanged     = "playback_sessions_changed"
	EventMarkersUpdated              = "markers_updated"
	EventMarkerThumbnailReady        = "marker_thumbnail_ready"
	EventSubtitleReady               = "subtitle_ready"
	EventSubtitleTimingChanged       = "subtitle_timing_changed"
	EventSubtitleSyncUpdated         = "subtitle_sync_updated"
	EventUserDisabled                = "user_disabled"
	EventUserDeleted                 = "user_deleted"
	EventSettingsChanged             = "settings_changed"
	EventPolicyChanged               = "policy_changed"
	EventMarkerProviderConfigChanged = "marker_provider_config_changed"
	EventNodePoolChanged             = "node_pool_changed"
	EventOperationalLogAppended      = "operational_log_appended"
	EventAuditLogAppended            = "audit_log_appended"
	EventEventsNotification          = "events_notification"
	EventPlaybackControlRelay        = "playback_control_relay"
	// EventItemUpdated is published on ChannelAdmin after an admin edits an
	// item's metadata.
	EventItemUpdated = "item:updated"
	// EventPluginsChanged is published on ChannelAdmin by the API server after
	// every plugin lifecycle change (install, enable, disable, config save,
	// auto-update, uninstall) so every API replica reconciles its resident
	// plugins at once instead of on its next poll, and its plugin event
	// dispatcher rebuilds its subscriber index.
	EventPluginsChanged = "plugins_changed"
	// EventPluginTasksChanged is published on ChannelAdmin by the API server
	// after a plugin task binding write, so every API replica re-syncs its
	// plugin scheduled tasks. Replicas also re-sync on EventPluginsChanged.
	EventPluginTasksChanged = "plugin_tasks_changed"
	// EventCatalogItemChanged is published on ChannelCatalog after an admin
	// changes one catalog item's identity, fields or artwork outside a scan.
	// The payload is the content ID; every API node evicts the cached home
	// rails that list it.
	EventCatalogItemChanged = "catalog_item_changed"
)

// EventNodeUnreachable is published on ChannelAdmin when an API server could
// not connect to a transcode node, so the other API servers stop selecting it
// before their next health sweep. The payload is JSON naming the node URL and
// the announcing process.
const EventNodeUnreachable = "node_unreachable"

// EventAuthProvidersChanged is published on ChannelAdmin after an auth
// binding write, so every API replica rebuilds its sign-in providers without
// a restart. Plugin install, config and removal changes arrive as
// EventPluginsChanged and trigger the same rebuild.
const EventAuthProvidersChanged = "auth_providers_changed"

// EventUserSessionsRevoked is published on ChannelAdmin with a user ID whose
// login sessions were revoked, so every API replica drops that account's
// in-memory Jellyfin-compatible sessions.
const EventUserSessionsRevoked = "user_sessions_revoked"

// EventLoginSessionsEnded is published on ChannelAdmin with a user ID, one or
// more of whose login sessions ended while the account stays signed in
// elsewhere: a sign-out, an administrator ending one session. Every API
// server checks the login sessions behind that account's open media
// responses again and ends the responses of those that are gone. It is not
// EventUserSessionsRevoked, which also empties the account's cached
// Jellyfin-compatible sessions and the cached Insights tabs.
const EventLoginSessionsEnded = "login_sessions_ended"

// EventTranscodeMoveRequested is published on ChannelTranscodeMove by the API
// server relaying for a proxy that cannot reach the transcode node serving a
// transport whose recipe lives in the shared node recipe store. The API server that owns the session moves
// the transcode to another node; the payload is a noderecipe.MoveRequest.
const EventTranscodeMoveRequested = "transcode_move_requested"

// EventNodeDrainChanged is published on ChannelAdmin by the API server a
// transcode node tells (its health-changed call) that it started or stopped
// draining, with the node's stream_nodes id as the payload, so every API
// server rechecks that node instead of waiting for its next health sweep.
// Draining means the node takes no new work; see nodepool.DrainState.
const EventNodeDrainChanged = "node_drain_changed"

// EventRemotePlaybackChanged is the only event on ChannelRemotePlayback. The
// payload is the publishing node, the user ID and the profile ID, separated
// by spaces. Nodes still poll, so a lost event only delays a device.
const EventRemotePlaybackChanged = "remote_playback_changed"

// ---------------------------------------------------------------------------
// Event
// ---------------------------------------------------------------------------

// Event represents a cache invalidation event transmitted over pub/sub.
type Event struct {
	Type    string `json:"type"`    // e.g. "user_disabled", "scan_complete"
	Payload string `json:"payload"` // e.g. user ID, library ID
}

// EventHandler is a callback invoked when an event is received on a
// subscribed channel.
type EventHandler func(event Event)

// ---------------------------------------------------------------------------
// EventBus interface
// ---------------------------------------------------------------------------

// EventBus is the interface for publishing and subscribing to cache
// invalidation events. When Redis is not configured the factory returns
// a no-op implementation so callers never need nil checks.
type EventBus interface {
	// Publish sends an event on the given channel.
	Publish(ctx context.Context, channel string, event Event) error

	// Subscribe registers a handler for events on the given channel.
	// The handler is called in a dedicated goroutine.
	Subscribe(ctx context.Context, channel string, handler EventHandler) error

	// Close tears down the bus and stops all subscriber goroutines.
	// It is safe to call Close multiple times.
	Close() error
}

// NewEventBus returns an EventBus. When cfg has no URL a no-op
// implementation is returned that silently succeeds on every call and
// has zero external dependencies.
func NewEventBus(cfg config.RedisConfig) EventBus {
	if cfg.URL == "" {
		return &NoopEventBus{}
	}
	return newRedisEventBus(cfg)
}

// ---------------------------------------------------------------------------
// NoopEventBus
// ---------------------------------------------------------------------------

// NoopEventBus is a silent no-op implementation of EventBus used when
// Redis is not configured. All methods return nil without doing anything.
type NoopEventBus struct{}

// Publish is a no-op that always returns nil.
func (n *NoopEventBus) Publish(_ context.Context, _ string, _ Event) error { return nil }

// Subscribe is a no-op that always returns nil. The handler is never called.
func (n *NoopEventBus) Subscribe(_ context.Context, _ string, _ EventHandler) error { return nil }

// Close is a no-op that always returns nil. Safe to call multiple times.
func (n *NoopEventBus) Close() error { return nil }

// ---------------------------------------------------------------------------
// RedisEventBus
// ---------------------------------------------------------------------------

// eventDispatchBuffer is the per-subscriber queue size on a shared channel,
// matching go-redis's default PubSub channel buffer.
const eventDispatchBuffer = 100

// eventDropLogInterval throttles per-subscriber full-queue drop warnings.
const eventDropLogInterval = 5 * time.Second

// eventSubscriber receives decoded events for one Subscribe caller on its own
// goroutine so a slow handler cannot stall another subscriber on the same
// channel. Its bounded ring buffer drops the oldest queued event when full so
// the shared reader never blocks and a transient burst never loses the final
// invalidation (such as settings_changed).
type eventSubscriber struct {
	handler EventHandler
	notify  chan struct{}

	mu          sync.Mutex
	ring        []Event
	head        int
	count       int
	dropped     uint64
	lastDropLog time.Time
}

func newEventSubscriber(handler EventHandler) *eventSubscriber {
	return &eventSubscriber{
		handler: handler,
		notify:  make(chan struct{}, 1),
	}
}

func (s *eventSubscriber) enqueue(evt Event) (dropped uint64, shouldLog bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ring == nil {
		s.ring = make([]Event, eventDispatchBuffer)
	}
	if s.count == len(s.ring) {
		s.ring[s.head] = evt
		s.head = (s.head + 1) % len(s.ring)
		s.dropped++
		now := time.Now()
		if s.lastDropLog.IsZero() || now.Sub(s.lastDropLog) >= eventDropLogInterval {
			s.lastDropLog = now
			dropped = s.dropped
			shouldLog = true
		}
	} else {
		tail := (s.head + s.count) % len(s.ring)
		s.ring[tail] = evt
		s.count++
	}
	select {
	case s.notify <- struct{}{}:
	default:
	}
	return dropped, shouldLog
}

func (s *eventSubscriber) dequeue() (Event, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.count == 0 {
		return Event{}, false
	}
	evt := s.ring[s.head]
	s.ring[s.head] = Event{}
	s.head = (s.head + 1) % len(s.ring)
	s.count--
	return evt, true
}

// channelSub owns the single Redis pub/sub connection shared by every
// subscriber to one scoped Redis channel.
type channelSub struct {
	channel string

	// ready closes once the initial SUBSCRIBE completes (or fails). While open,
	// concurrent Subscribe calls for the same channel wait on ready instead of
	// dialing a second connection.
	ready   chan struct{}
	initErr error

	pubsub *redis.PubSub
	cancel context.CancelFunc

	mu   sync.Mutex
	subs []*eventSubscriber
}

// RedisEventBus implements EventBus using Redis pub/sub. Subscribers to the
// same channel share one Redis pub/sub connection and receive events on their
// own goroutines, avoiding a socket per subscriber while preserving per-handler
// isolation. Events are JSON-serialized before being published.
type RedisEventBus struct {
	client *redis.Client
	// db is the database number the client selects; see redisChannel.
	db int

	// Set for a Sentinel URL only. Each channel connection pings its server
	// every pingInterval and leaves one that has been silent for silenceLimit.
	pingInterval time.Duration
	silenceLimit time.Duration

	mu       sync.Mutex
	channels map[string]*channelSub
	once     sync.Once // ensures Close is idempotent
	done     chan struct{}
}

// newRedisEventBus creates a RedisEventBus connected to the Redis cfg names.
// Its client honors context deadlines, so a publish to a Redis that stopped
// answering returns when its caller's deadline passes, not after the URL's
// read timeout. A subscription's receives already passed their context to the
// socket; now the handshake of its next connection does too.
func newRedisEventBus(cfg config.RedisConfig) *RedisEventBus {
	client, sentinel, err := newRedisClient(cfg, "events", true)
	if err != nil {
		client = redis.NewClient(unparsedRedisOptions(cfg, err))
	}
	return newRedisEventBusFromClient(client, sentinel)
}

// newRedisEventBusFromClient creates a RedisEventBus on client. sentinel says
// whether the client follows the master of a Sentinel deployment.
func newRedisEventBusFromClient(client *redis.Client, sentinel bool) *RedisEventBus {
	bus := &RedisEventBus{
		client:   instrumentRedis(client, "events"),
		db:       client.Options().DB,
		channels: make(map[string]*channelSub),
		done:     make(chan struct{}),
	}
	if sentinel {
		bus.pingInterval, bus.silenceLimit = 3*time.Second, 10*time.Second
	}
	return bus
}

// unparsedRedisOptions treats a value that is not a URL as a bare address,
// applying the validated database override before the client is built.
// Anything else can carry passwords, and go-redis quotes the address in dial
// errors, so every command fails with the parse error instead.
func unparsedRedisOptions(cfg config.RedisConfig, parseErr error) *redis.Options {
	if isBareRedisAddress(cfg.URL) {
		db, err := config.NormalizeRedisDB(cfg.DB)
		if err == nil {
			options := &redis.Options{Addr: cfg.URL, ContextTimeoutEnabled: true}
			if db != "" {
				// NormalizeRedisDB has already validated the integer.
				options.DB, _ = strconv.Atoi(db)
			}
			return options
		}
		parseErr = err
	}
	return &redis.Options{
		Addr: "invalid-redis-url",
		Dialer: func(context.Context, string, string) (net.Conn, error) {
			return nil, parseErr
		},
	}
}

// isBareRedisAddress reports whether value is a host:port with a numeric
// port, or the path of a socket. A host name, the zone of an IPv6 address
// and the parts of a path are made of letters, digits, dots, hyphens and
// underscores.
func isBareRedisAddress(value string) bool {
	if strings.HasPrefix(value, "/") {
		return strings.Trim(value, redisHostNameCharacters+"/") == ""
	}
	host, port, err := net.SplitHostPort(value)
	if err != nil {
		return false
	}
	address, zone, _ := strings.Cut(host, "%")
	if strings.Trim(zone, redisHostNameCharacters) != "" {
		return false
	}
	if net.ParseIP(address) == nil && (zone != "" || strings.Trim(address, redisHostNameCharacters) != "") {
		return false
	}
	_, err = strconv.ParseUint(port, 10, 16)
	return err == nil
}

const redisHostNameCharacters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789.-_"

// redisChannel returns the Redis channel that carries an event-bus channel
// for a client on the given database number. Redis delivers a published
// message to every subscriber of a channel whatever database either
// connection selected, so installs that share one Redis server on different
// database numbers would otherwise receive each other's events. Database 0
// keeps the bare name, which is the name every node used before channels were
// scoped. So does a negative number: go-redis accepts one in a URL and leaves
// the connection on database 0.
func redisChannel(channel string, db int) string {
	if db <= 0 {
		return channel
	}
	return channel + "@db" + strconv.Itoa(db)
}

// eventBusChannels are the channels a starting server subscribes to. Redis
// refuses a subscription that the user's ACL does not grant, and a refused
// subscription stops the start.
var eventBusChannels = []string{ChannelCatalog, ChannelAdmin, ChannelPlayback, ChannelTranscodeMove, ChannelPlaybackControl, ChannelLogs, ChannelEvents}

// CheckEventBusChannels subscribes client to every event bus channel on its
// database number, as a starting server does, and returns the error Redis
// answers with. It leaves no subscription behind.
func CheckEventBusChannels(ctx context.Context, client *redis.Client) error {
	db := client.Options().DB
	channels := make([]string, 0, len(eventBusChannels))
	for _, channel := range eventBusChannels {
		channels = append(channels, redisChannel(channel, db))
	}
	pubsub := client.Subscribe(ctx, channels...)
	defer func() { _ = pubsub.Close() }()
	// Redis refuses the whole command when its ACL denies one channel, but a
	// compatible server or a proxy can answer each channel on its own, so
	// every channel's confirmation is read.
	for confirmed := 0; confirmed < len(channels); {
		msg, err := pubsub.Receive(ctx)
		if err != nil {
			return err
		}
		if _, ok := msg.(*redis.Subscription); ok {
			confirmed++
		}
	}
	return nil
}

// eventPublishTimeout is the longest a publish waits. Background jobs publish
// with their whole run's context, which has no deadline or one hours away.
// With the default Redis timeouts, go-redis's four attempts take up to about
// this long to give up on a server that stopped answering, so a shorter limit
// would drop events that a brief stall only delays.
const eventPublishTimeout = 20 * time.Second

// Publish serializes the event as JSON and publishes it on the given
// channel, scoped to the bus's database number. It gives up when ctx's
// deadline passes or after eventPublishTimeout, whichever comes first.
func (r *RedisEventBus) Publish(ctx context.Context, channel string, event Event) error {
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, eventPublishTimeout)
	defer cancel()
	return r.client.Publish(ctx, redisChannel(channel, r.db), data).Err()
}

// PublishEvent publishes event on channel through client, the way the event
// bus does, for a caller with its own client. Only a client whose sockets honor
// ctx's deadline (NewDeadlineRedisClientForRole) gives up at that deadline.
func PublishEvent(ctx context.Context, client *redis.Client, channel string, event Event) error {
	data, _ := json.Marshal(event) // Event holds only strings.
	return client.Publish(ctx, redisChannel(channel, client.Options().DB), data).Err()
}

// Subscribe registers handler on the given channel, scoped to the bus's
// database number. Multiple subscribers to the same channel share one Redis
// pub/sub connection; each handler runs in its own goroutine so a slow handler
// cannot stall another subscriber on the same channel.
func (r *RedisEventBus) Subscribe(ctx context.Context, channel string, handler EventHandler) error {
	scoped := redisChannel(channel, r.db)

	for {
		r.mu.Lock()
		if r.isClosed() {
			r.mu.Unlock()
			return errors.New("redis event bus is closed")
		}
		if existing, ok := r.channels[scoped]; ok {
			r.mu.Unlock()
			select {
			case <-existing.ready:
				if existing.initErr != nil {
					// The in-flight initializer failed (for example its caller
					// context expired); loop to retry with this caller's ctx.
					continue
				}
				return r.attachSubscriber(existing, handler)
			case <-ctx.Done():
				return ctx.Err()
			case <-r.done:
				return errors.New("redis event bus is closed")
			}
		}

		// Claim initialization for this channel so concurrent Subscribe calls
		// wait on cs.ready instead of opening duplicate Redis connections.
		subCtx, cancel := context.WithCancel(ctx)
		cs := &channelSub{channel: scoped, ready: make(chan struct{}), cancel: cancel}
		r.channels[scoped] = cs
		r.mu.Unlock()

		return r.initChannelSub(subCtx, cancel, scoped, cs, handler)
	}
}

func (r *RedisEventBus) initChannelSub(subCtx context.Context, cancel context.CancelFunc, scoped string, cs *channelSub, handler EventHandler) error {
	pubsub := r.client.Subscribe(subCtx, scoped)

	// Wait for the subscription to be confirmed before exposing the channel.
	if _, err := pubsub.Receive(subCtx); err != nil {
		cancel()
		_ = pubsub.Close()
		r.failChannelInit(scoped, cs, err)
		return err
	}

	// A Sentinel subscription pings and redials for as long as the bus is
	// open, which can be long after the caller's context has ended.
	listenCtx, stopListening := context.WithCancel(context.Background())

	sub := newEventSubscriber(handler)

	r.mu.Lock()
	if r.isClosed() {
		r.mu.Unlock()
		cancel()
		stopListening()
		_ = pubsub.Close()
		cs.initErr = errors.New("redis event bus is closed")
		close(cs.ready)
		return cs.initErr
	}
	cs.pubsub = pubsub
	cs.cancel = func() { cancel(); stopListening() }
	cs.mu.Lock()
	cs.subs = append(cs.subs, sub)
	cs.mu.Unlock()
	close(cs.ready)
	r.mu.Unlock()

	go r.deliver(sub)
	if r.silenceLimit > 0 {
		go r.keepAlive(listenCtx, pubsub)
		go r.listenToMaster(listenCtx, pubsub, cs)
	} else {
		go r.listen(pubsub, cs)
	}
	return nil
}

func (r *RedisEventBus) failChannelInit(scoped string, cs *channelSub, err error) {
	r.mu.Lock()
	if r.channels[scoped] == cs {
		delete(r.channels, scoped)
	}
	cs.initErr = err
	close(cs.ready)
	r.mu.Unlock()
}

func (r *RedisEventBus) attachSubscriber(cs *channelSub, handler EventHandler) error {
	sub := newEventSubscriber(handler)
	r.mu.Lock()
	if r.isClosed() {
		r.mu.Unlock()
		return errors.New("redis event bus is closed")
	}
	cs.mu.Lock()
	cs.subs = append(cs.subs, sub)
	cs.mu.Unlock()
	r.mu.Unlock()

	go r.deliver(sub)
	return nil
}

func (r *RedisEventBus) isClosed() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

func (r *RedisEventBus) deliver(sub *eventSubscriber) {
	for {
		for {
			if r.isClosed() {
				return
			}
			evt, ok := sub.dequeue()
			if !ok {
				break
			}
			sub.handler(evt)
		}
		select {
		case <-sub.notify:
		case <-r.done:
			return
		}
	}
}

func (r *RedisEventBus) dispatch(cs *channelSub, payload string) {
	var evt Event
	if err := json.Unmarshal([]byte(payload), &evt); err != nil {
		// Skip malformed messages.
		return
	}
	cs.mu.Lock()
	subs := slices.Clone(cs.subs)
	cs.mu.Unlock()

	for _, sub := range subs {
		if dropped, shouldLog := sub.enqueue(evt); shouldLog {
			slog.Warn("redis event bus: subscriber queue full, dropped oldest event",
				"component", "cache",
				"channel", cs.channel,
				"event_type", evt.Type,
				"dropped", dropped,
			)
		}
	}
}

// listen reads messages from the shared pub/sub channel and fans them out to
// every subscriber registered on cs.
func (r *RedisEventBus) listen(pubsub *redis.PubSub, cs *channelSub) {
	ch := pubsub.Channel()
	for {
		select {
		case msg, ok := <-ch:
			if !ok {
				return
			}
			r.dispatch(cs, msg.Payload)
		case <-r.done:
			return
		}
	}
}

// listenToMaster is listen for a Sentinel deployment, where the server behind
// a subscription can stop being the master.
//
// go-redis reconnects a subscription only when its connection breaks. A
// master that freezes or drops off the network leaves the connection open
// and silent, so after Sentinel promotes a replica the bus would publish to
// the new master and keep listening to the old one. Here each receive has a
// deadline, keepAlive makes a healthy server answer within it, and go-redis
// drops a connection whose deadline passes. The next connection goes to the
// master Sentinel names at that moment.
func (r *RedisEventBus) listenToMaster(ctx context.Context, pubsub *redis.PubSub, cs *channelSub) {
	for {
		receiveCtx, cancel := context.WithTimeout(ctx, r.silenceLimit)
		msg, err := pubsub.Receive(receiveCtx)
		cancel()
		if err != nil {
			if !redial(ctx, pubsub) {
				return
			}
			continue
		}
		message, ok := msg.(*redis.Message)
		if !ok {
			// A pong or a subscription confirmation.
			continue
		}
		r.dispatch(cs, message.Payload)
	}
}

// redial retries until the subscription has a connection again, and reports
// false when ctx ended first, which Close does. It runs outside the receive
// deadline, which is for a server that has gone silent and not for the time
// a new connection takes. The client's dial, read and write timeouts limit
// each attempt.
func redial(ctx context.Context, pubsub *redis.PubSub) bool {
	for {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(100 * time.Millisecond):
		}
		if pubsub.Ping(ctx) == nil {
			return true
		}
	}
}

// keepAlive pings the subscription's server, so that an idle subscription
// still hears from a healthy one.
func (r *RedisEventBus) keepAlive(ctx context.Context, pubsub *redis.PubSub) {
	ticker := time.NewTicker(r.pingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// A failed ping needs no handling: listenToMaster sees the same
			// broken or silent connection.
			_ = pubsub.Ping(ctx)
		}
	}
}

// Close stops all subscriber goroutines, closes each channel's pub/sub
// connection, and closes the Redis client. It is safe to call Close multiple
// times; only the first call has any effect.
func (r *RedisEventBus) Close() error {
	var firstErr error
	r.once.Do(func() {
		close(r.done)

		r.mu.Lock()
		type closingChannel struct {
			cancel context.CancelFunc
			pubsub *redis.PubSub
		}
		channels := make([]closingChannel, 0, len(r.channels))
		for _, cs := range r.channels {
			channels = append(channels, closingChannel{cancel: cs.cancel, pubsub: cs.pubsub})
		}
		r.channels = nil
		r.mu.Unlock()

		// End every channel's contexts before closing its pub/sub. A Sentinel
		// subscription that is redialling holds its lock until the dial ends,
		// and Close would otherwise wait for each of them in turn.
		for _, cs := range channels {
			if cs.cancel != nil {
				cs.cancel()
			}
		}
		for _, cs := range channels {
			if cs.pubsub != nil {
				if err := cs.pubsub.Close(); err != nil && firstErr == nil {
					firstErr = err
				}
			}
		}

		if err := CloseRedisClient(r.client); err != nil && firstErr == nil {
			firstErr = err
		}
	})
	return firstErr
}

// ---------------------------------------------------------------------------
// Redis client factory
// ---------------------------------------------------------------------------

// NewRedisClientForRole associates all standalone or Sentinel operations and
// pool pressure with a bounded operational role.
func NewRedisClientForRole(cfg config.RedisConfig, role string) (*redis.Client, error) {
	return newRedisClientForRole(cfg, role, false)
}

// NewDeadlineRedisClientForRole is NewRedisClientForRole for callers that must
// not wait past their context's deadline, such as a sweep other work waits on.
// Its socket reads and writes honor that deadline, so a Redis that stops
// answering frees the connection when the caller gives up instead of holding
// it for the URL's read timeout, which may be unlimited.
func NewDeadlineRedisClientForRole(cfg config.RedisConfig, role string) (*redis.Client, error) {
	return newRedisClientForRole(cfg, role, true)
}

func newRedisClientForRole(cfg config.RedisConfig, role string, honorContextDeadlines bool) (*redis.Client, error) {
	if cfg.URL == "" {
		return nil, nil
	}
	client, _, err := newRedisClient(cfg, role, honorContextDeadlines)
	if err != nil {
		return nil, err
	}
	return instrumentRedis(client, role), nil
}

// newRedisClient builds the client cfg names and reports whether its URL is
// a Sentinel URL. A Sentinel client asks Sentinel for the master each time it
// opens a connection, and closes its pooled connections when Sentinel
// announces a new master.
func newRedisClient(cfg config.RedisConfig, role string, honorContextDeadlines bool) (*redis.Client, bool, error) {
	options, failover, err := cfg.Options()
	if err != nil {
		return nil, false, err
	}
	if failover != nil {
		if honorContextDeadlines {
			failover.ContextTimeoutEnabled = true
			keepSocketDeadlines(&failover.ReadTimeout, &failover.WriteTimeout)
		}
		// An unsaved connection check must not reserve ports on this node.
		if role != "checks" {
			// go-redis passes the selected master to this dialer on the first
			// connection and after failover. Keep its usual TLS and timeout settings.
			dial := redis.NewDialer(&redis.Options{DialTimeout: failover.DialTimeout, TLSConfig: failover.TLSConfig})
			failover.Dialer = func(ctx context.Context, network, addr string) (net.Conn, error) {
				netguard.ReserveLocalAddress(ctx, addr)
				return dial(ctx, network, addr)
			}
		}
		return redis.NewFailoverClient(failover), true, nil
	}
	if honorContextDeadlines {
		options.ContextTimeoutEnabled = true
		keepSocketDeadlines(&options.ReadTimeout, &options.WriteTimeout)
	}
	return redis.NewClient(options), false, nil
}

// keepSocketDeadlines turns a negative timeout into -1, which go-redis reads
// as no timeout of its own, so the context's deadline still reaches the
// socket. go-redis sets no socket deadline at all, context or not, for any
// other negative timeout, such as the -1s a URL's read_timeout=-1s gives.
func keepSocketDeadlines(timeouts ...*time.Duration) {
	for _, timeout := range timeouts {
		if *timeout < 0 {
			*timeout = -1
		}
	}
}
