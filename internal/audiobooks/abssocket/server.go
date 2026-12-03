// Package abssocket is the Socket.IO endpoint Audiobookshelf clients connect
// to (/socket.io and /abs/socket.io on the ABS listener). It behaves as
// Audiobookshelf 2.38's SocketAuthority: a socket opens unauthenticated, an
// "auth" event with the client's token makes it a user's socket and answers
// "init", and a refused token answers "auth_failed" while the socket stays
// open for another try. Unlike SocketAuthority, the server checks each
// signed-in socket's credential again every AuthorityInterval and drops a
// socket whose sign-in was revoked, so an account signed out everywhere or
// demoted stops receiving its own and administrators' events.
//
// Events reach every API server. The ABS handler publishes each event
// (abs.SocketMessage) on the events hub's audiobookshelf channel, which
// carries it to every server over Redis; each server delivers it to the
// sockets it holds that the event addresses. Changes made outside the ABS
// API reach ABS sockets the same way: each server turns the native hub
// events it receives (progress, item metadata, finished scans) into ABS
// events for its own sockets. The only per-server state is the sockets
// themselves and a cache of the users online on other servers.
package abssocket

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/zishang520/socket.io/v2/socket"

	"github.com/Silo-Server/silo-server/internal/activitylog"
	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/events"
)

// Backend is what the server needs from the ABS handler.
type Backend interface {
	AuthenticateSocket(ctx context.Context, token string) (abs.SocketPrincipal, error)
	RecheckSocket(ctx context.Context, p abs.SocketPrincipal) (abs.SocketPrincipal, error)
	SocketPayload(ctx context.Context, p abs.SocketPrincipal, m abs.SocketMessage) (any, bool)
}

// Hub is the slice of *events.Hub the server uses.
type Hub interface {
	PublishJSON(ctx context.Context, channel events.EventChannel, event string, data any, opts events.PublishOptions) error
	Subscribe() (<-chan events.Envelope, func())
	SourceID() string
}

// Options configures a Server.
type Options struct {
	// Hub carries events between API servers. Nil keeps them on this
	// server.
	Hub Hub
	// CancelLibraryScan cancels a library's scans for an administrator's
	// cancel_scan event. Nil ignores the event.
	CancelLibraryScan func(ctx context.Context, libraryID int) error
	// PresenceInterval is how often the server republishes the users online
	// on it; others forget them after three intervals. Zero means 30s.
	PresenceInterval time.Duration
	// AuthorityInterval is how often the server rechecks each signed-in
	// socket's credential, role and libraries. Zero means 30s.
	AuthorityInterval time.Duration
	// AuthDeadline is how long a newly connected socket may remain
	// unauthenticated before the server disconnects it. Zero means 15s.
	AuthDeadline time.Duration
	// MaxUnauthenticated bounds concurrent unauthenticated connections. Zero
	// means 256.
	MaxUnauthenticated int
	// Audit records admin socket commands (cancel_scan, message_all_users) in
	// Silo's activity log when Writer is non-nil.
	Audit abs.AuditLog
}

// Hub event names on events.ChannelAudiobookshelf.
const (
	hubMessage  = "message"
	hubPresence = "presence"
)

// eventUserUpdated is the event whose queued copies coalesce per user.
const eventUserUpdated = "user_updated"

const (
	authTimeout               = 15 * time.Second
	buildTimeout              = 10 * time.Second
	publishTimeout            = 5 * time.Second
	workQueueSize             = 256
	defaultAuthDeadline       = 15 * time.Second
	defaultMaxUnauthenticated = 256
	presenceCoalesceWindow    = 200 * time.Millisecond
)

// Server is the Socket.IO server. Construct one per process.
type Server struct {
	io           *socket.Server
	backend      Backend
	hub          Hub
	cancelScan   func(ctx context.Context, libraryID int) error
	audit        abs.AuditLog
	presenceIv   time.Duration
	authorityIv  time.Duration
	authDeadline time.Duration
	maxUnauth    int

	closeOnce  sync.Once
	quit       chan struct{}
	wg         sync.WaitGroup
	work       chan *abs.SocketMessage
	presenceCh chan struct{}

	mu      sync.Mutex
	clients map[socket.SocketId]*client
	// pendingUser holds the queued user_updated message of each user, so a
	// burst of changes builds one user object.
	pendingUser map[string]*abs.SocketMessage
	// remote lists the users online on other servers, by server.
	remote map[string]remotePresence
	// presenceShared reports that the last snapshot this server published
	// listed someone, so an empty one is still owed when they leave.
	presenceShared bool
	presenceLast   time.Time
	presenceDirty  bool
	// dropping is set while the work queue is full.
	dropping atomic.Bool
}

type client struct {
	sock      *socket.Socket
	principal *abs.SocketPrincipal // nil until the socket authenticates
	clientIP  string
	peerAddr  string
	userAgent string
	authTimer *time.Timer
}

type remotePresence struct {
	users []onlineUser
	at    time.Time
}

// onlineUser is one user's entry in a presence snapshot: getUsersOnline's
// toJSONForPublic plus the user's socket count.
type onlineUser struct {
	Key         string               `json:"key"`
	User        abs.SocketPublicUser `json:"user"`
	Connections int                  `json:"connections"`
}

// New builds a Server for backend and starts delivering hub events. Close
// stops it.
func New(backend Backend, opts Options) *Server {
	hub := opts.Hub
	if hub == nil {
		hub = events.NewHub(ulid.Make().String(), nil)
	}
	interval := opts.PresenceInterval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	authorityIv := opts.AuthorityInterval
	if authorityIv <= 0 {
		authorityIv = 30 * time.Second
	}
	authDeadline := opts.AuthDeadline
	if authDeadline <= 0 {
		authDeadline = defaultAuthDeadline
	}
	maxUnauth := opts.MaxUnauthenticated
	if maxUnauth <= 0 {
		maxUnauth = defaultMaxUnauthenticated
	}
	s := &Server{
		io:           socket.NewServer(nil, socket.DefaultServerOptions()),
		backend:      backend,
		hub:          hub,
		cancelScan:   opts.CancelLibraryScan,
		audit:        opts.Audit,
		presenceIv:   interval,
		authorityIv:  authorityIv,
		authDeadline: authDeadline,
		maxUnauth:    maxUnauth,
		quit:         make(chan struct{}),
		work:         make(chan *abs.SocketMessage, workQueueSize),
		presenceCh:   make(chan struct{}, 1),
		clients:      make(map[socket.SocketId]*client),
		pendingUser:  make(map[string]*abs.SocketMessage),
		remote:       make(map[string]remotePresence),
	}
	_ = s.io.On("connection", func(args ...any) {
		if len(args) == 0 {
			return
		}
		if sock, ok := args[0].(*socket.Socket); ok {
			s.onConnection(sock)
		}
	})
	envelopes, unsubscribe := hub.Subscribe()
	s.wg.Add(5)
	go func() {
		defer s.wg.Done()
		s.readHub(envelopes)
	}()
	go func() {
		defer s.wg.Done()
		<-s.quit
		unsubscribe()
	}()
	go func() {
		defer s.wg.Done()
		s.runWork()
	}()
	go func() {
		defer s.wg.Done()
		s.heartbeat()
	}()
	go func() {
		defer s.wg.Done()
		s.recheckAuthority()
	}()
	return s
}

// Handler returns the http.Handler to mount at /socket.io/.
func (s *Server) Handler() http.Handler {
	return s.io.ServeHandler(nil)
}

// Close disconnects every socket and stops delivering events. Safe to call
// multiple times.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		close(s.quit)
		s.mu.Lock()
		for _, c := range s.clients {
			if c.authTimer != nil {
				c.authTimer.Stop()
			}
		}
		s.mu.Unlock()
		s.io.Close(nil)
		s.wg.Wait()
	})
}

func (s *Server) closed() bool {
	select {
	case <-s.quit:
		return true
	default:
		return false
	}
}

func (s *Server) opContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	stop := make(chan struct{})
	go func() {
		select {
		case <-s.quit:
			cancel()
		case <-stop:
		case <-ctx.Done():
		}
	}()
	return ctx, func() {
		close(stop)
		cancel()
	}
}

// PublishSocket sends m to the sockets it addresses on every server.
// Satisfies abs.SocketPublisher.
func (s *Server) PublishSocket(ctx context.Context, m abs.SocketMessage) {
	ctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	if err := s.hub.PublishJSON(ctx, events.ChannelAudiobookshelf, hubMessage, m, events.PublishOptions{V2Only: true}); err != nil {
		slog.WarnContext(ctx, "abs socket: publish to other servers failed", "component", "audiobooks", "event", m.Event, "err", err)
	}
}

// ---------------------------------------------------------------------------
// Connections
// ---------------------------------------------------------------------------

func (s *Server) onConnection(sock *socket.Socket) {
	ip, peer, ua := socketClientMeta(sock)
	c := &client{sock: sock, clientIP: ip, peerAddr: peer, userAgent: ua}
	s.mu.Lock()
	unauth := 0
	for _, existing := range s.clients {
		if existing.principal == nil {
			unauth++
		}
	}
	if unauth >= s.maxUnauth {
		s.mu.Unlock()
		sock.Disconnect(true)
		return
	}
	sid := sock.Id()
	c.authTimer = time.AfterFunc(s.authDeadline, func() {
		s.mu.Lock()
		cur := s.clients[sid]
		stale := cur != nil && cur == c && cur.principal == nil
		s.mu.Unlock()
		if stale {
			sock.Disconnect(true)
		}
	})
	s.clients[sid] = c
	s.mu.Unlock()

	_ = sock.On("auth", func(args ...any) { s.authenticate(sock, pickToken(args)) })
	_ = sock.On("ping", func(...any) { _ = sock.Emit("pong") })
	_ = sock.On("cancel_scan", func(args ...any) { s.onCancelScan(sock, args) })
	_ = sock.On("message_all_users", func(args ...any) { s.onMessageAllUsers(sock, args) })
	_ = sock.On("disconnect", func(...any) { s.onDisconnect(sock) })
}

func socketClientMeta(sock *socket.Socket) (ip, peer, ua string) {
	if hc := sock.Request(); hc != nil {
		if req := hc.Request(); req != nil {
			ip = clientip.FromContext(req.Context())
			peer = clientip.PeerFromContext(req.Context())
			ua = req.UserAgent()
			if ip == "" && req.RemoteAddr != "" {
				ip = stripAddrPort(req.RemoteAddr)
			}
		}
	}
	if ip == "" {
		if hs := sock.Handshake(); hs != nil && hs.Address != "" {
			ip = stripAddrPort(hs.Address)
		}
	}
	return ip, peer, ua
}

func stripAddrPort(addr string) string {
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

func (s *Server) clientContext(parent context.Context, ip, peer string) context.Context {
	ctx := parent
	if ip != "" {
		ctx = clientip.SetContext(ctx, ip)
	}
	if peer != "" {
		ctx = clientip.SetPeerContext(ctx, peer)
	}
	return ctx
}

// authenticate is SocketAuthority.authenticateSocket. A refused token
// answers auth_failed and leaves the socket open; a check that could not run
// drops the transport so the client reconnects and tries again.
func (s *Server) authenticate(sock *socket.Socket, token string) {
	s.mu.Lock()
	var ip, peer string
	if c := s.clients[sock.Id()]; c != nil {
		ip, peer = c.clientIP, c.peerAddr
	}
	s.mu.Unlock()

	ctx, cancel := s.opContext(s.clientContext(context.Background(), ip, peer), authTimeout)
	defer cancel()
	p, err := s.backend.AuthenticateSocket(ctx, token)
	var refused *abs.SocketAuthError
	if errors.As(err, &refused) {
		slog.DebugContext(ctx, "abs socket: auth refused", "component", "audiobooks", "sid", sock.Id(), "reason", refused.Message)
		_ = sock.Emit("auth_failed", map[string]any{"message": refused.Message})
		return
	}
	if err != nil {
		slog.WarnContext(ctx, "abs socket: auth check failed", "component", "audiobooks", "sid", sock.Id(), "err", err)
		sock.Conn().Close(false)
		return
	}
	s.mu.Lock()
	c, ok := s.clients[sock.Id()]
	if ok {
		c.principal = &p
		if c.authTimer != nil {
			c.authTimer.Stop()
			c.authTimer = nil
		}
	}
	s.mu.Unlock()
	if !ok {
		return // disconnected meanwhile
	}
	// Presence first: a server that delivers user_online then already
	// lists the user online.
	s.notifyPresenceChanged()
	s.publish(abs.SocketMessage{Event: "user_online", To: abs.SocketAudience{Kind: abs.SocketToAdmins}}, p.Public)
	init := map[string]any{"userId": p.UserID, "username": p.Username}
	if p.Admin {
		init["usersOnline"] = s.usersOnline()
	}
	_ = sock.Emit("init", init)
}

func (s *Server) onDisconnect(sock *socket.Socket) {
	s.mu.Lock()
	var p *abs.SocketPrincipal
	if c := s.clients[sock.Id()]; c != nil {
		p = c.principal
		if c.authTimer != nil {
			c.authTimer.Stop()
			c.authTimer = nil
		}
	}
	delete(s.clients, sock.Id())
	s.mu.Unlock()
	if p == nil {
		return
	}
	s.notifyPresenceChanged()
	s.publish(abs.SocketMessage{Event: "user_offline", To: abs.SocketAudience{Kind: abs.SocketToAdmins}}, p.Public)
}

// principalOf returns the user a socket acts as, or nil, along with its
// handshake client metadata.
func (s *Server) clientInfoOf(sock *socket.Socket) (*abs.SocketPrincipal, string, string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.clients[sock.Id()]; c != nil {
		return c.principal, c.clientIP, c.peerAddr, c.userAgent
	}
	return nil, "", "", ""
}

func (s *Server) auditSocketAdmin(p *abs.SocketPrincipal, ip, ua, path string, status int) {
	if s.audit.Writer == nil || p == nil {
		return
	}
	var uid *int
	if n, err := strconv.Atoi(p.UserID); err == nil {
		uid = &n
	}
	s.audit.Writer.Write(activitylog.LogEntry{
		Timestamp:  time.Now(),
		ClientIP:   ip,
		UserID:     uid,
		NodeID:     s.audit.NodeID,
		Method:     "SOCKET",
		Path:       path,
		StatusCode: status,
		UserAgent:  ua,
	})
}

// onCancelScan cancels a library's scans for an administrator.
func (s *Server) onCancelScan(sock *socket.Socket, args []any) {
	p, ip, peer, ua := s.clientInfoOf(sock)
	if p == nil || !p.Admin || s.cancelScan == nil || len(args) == 0 {
		return
	}
	id, _ := args[0].(string)
	libraryID, err := strconv.Atoi(id)
	if err != nil || !p.MayOpenLibrary(id) {
		return
	}
	ctx, cancel := s.opContext(s.clientContext(context.Background(), ip, peer), authTimeout)
	defer cancel()
	status := http.StatusOK
	if err := s.cancelScan(ctx, libraryID); err != nil {
		status = http.StatusInternalServerError
		slog.WarnContext(ctx, "abs socket: cancel scan failed", "component", "audiobooks", "library_id", libraryID, "err", err)
	}
	s.auditSocketAdmin(p, ip, ua, "/socket.io/cancel_scan/"+id, status)
}

// onMessageAllUsers sends an administrator's message to every user as
// admin_message.
func (s *Server) onMessageAllUsers(sock *socket.Socket, args []any) {
	p, ip, _, ua := s.clientInfoOf(sock)
	if p == nil || !p.Admin {
		return
	}
	message := ""
	if len(args) > 0 {
		if payload, ok := args[0].(map[string]any); ok {
			message, _ = payload["message"].(string)
		}
	}
	s.publish(abs.SocketMessage{Event: "admin_message", To: abs.SocketAudience{Kind: abs.SocketToAll}}, message)
	s.auditSocketAdmin(p, ip, ua, "/socket.io/message_all_users", http.StatusOK)
}

// publish sends an event with a fixed payload through the hub.
func (s *Server) publish(m abs.SocketMessage, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	m.Data = data
	s.PublishSocket(context.Background(), m)
}

// ---------------------------------------------------------------------------
// Delivery
// ---------------------------------------------------------------------------

// readHub hands each hub envelope meant for ABS sockets to dispatch. It
// never blocks on the database, so the hub's buffer keeps draining.
func (s *Server) readHub(envelopes <-chan events.Envelope) {
	for env := range envelopes {
		if env.Channel == events.ChannelAudiobookshelf && env.Event == hubPresence {
			s.storePresence(env)
			continue
		}
		if !s.hasUsers() {
			continue
		}
		if m, ok := translate(env); ok {
			s.dispatch(m)
		}
	}
}

// translate turns a hub envelope into the ABS event it means, if any.
func translate(env events.Envelope) (*abs.SocketMessage, bool) {
	switch {
	case env.Channel == events.ChannelAudiobookshelf && env.Event == hubMessage:
		var m abs.SocketMessage
		if json.Unmarshal(env.Data, &m) != nil || m.Event == "" {
			return nil, false
		}
		return &m, true
	case env.Channel == events.ChannelUserState && env.Event == "user_state.changed":
		return userStateMessage(env)
	case env.Channel == events.ChannelCatalog && env.Event == "catalog.item.changed":
		return itemChangedMessage(env)
	case env.Channel == events.ChannelScans && env.Event == "scan.completed":
		return scanCompletedMessage(env)
	}
	return nil, false
}

// userStateMessage turns a profile's native progress or watched change into
// user_updated for that profile, as ABS answers a progress change made
// through its API. The delivering server sends it only when the item is a
// book the profile sees. A change made through the ABS API is skipped: its
// handler sent the ABS events itself.
func userStateMessage(env events.Envelope) (*abs.SocketMessage, bool) {
	var payload struct {
		ProfileID string `json:"profile_id"`
		ContentID string `json:"content_id"`
		Change    string `json:"change"`
	}
	if env.Origin == events.OriginAudiobookshelf {
		return nil, false
	}
	if env.UserID == 0 || json.Unmarshal(env.Data, &payload) != nil || payload.ContentID == "" {
		return nil, false
	}
	if payload.Change != "progress" && payload.Change != "watched" {
		return nil, false
	}
	profileID := env.ProfileID
	if profileID == "" {
		profileID = payload.ProfileID
	}
	return &abs.SocketMessage{
		Event:      eventUserUpdated,
		To:         abs.SocketAudience{Kind: abs.SocketToPrincipal, UserID: strconv.Itoa(env.UserID), ProfileID: profileID},
		ContentIDs: []string{payload.ContentID},
	}, true
}

// itemChangedMessage turns a book's metadata change into item_updated for
// the users who may see it, as ABS reports a scanned or edited item.
func itemChangedMessage(env events.Envelope) (*abs.SocketMessage, bool) {
	var payload struct {
		LibraryID string `json:"library_id"`
		ContentID string `json:"content_id"`
		Change    string `json:"change"`
	}
	if json.Unmarshal(env.Data, &payload) != nil || payload.ContentID == "" || payload.Change != "metadata_updated" {
		return nil, false
	}
	to := abs.SocketAudience{Kind: abs.SocketToAll}
	if payload.LibraryID != "" {
		to = abs.SocketAudience{Kind: abs.SocketToLibrary, LibraryID: payload.LibraryID}
	}
	return &abs.SocketMessage{Event: abs.SocketItemUpdated, To: to, ContentIDs: []string{payload.ContentID}}, true
}

// scanCompletedMessage turns a finished scan that added items into
// items_added for the users who may open the library, as LibraryScanner
// reports the items a scan added.
func scanCompletedMessage(env events.Envelope) (*abs.SocketMessage, bool) {
	var run events.ScanRun
	if json.Unmarshal(env.Data, &run) != nil || run.Result == nil || run.Result.New <= 0 || run.StartedAt == nil || run.LibraryID <= 0 {
		return nil, false
	}
	return &abs.SocketMessage{
		Event: abs.SocketItemsAdded,
		To:    abs.SocketAudience{Kind: abs.SocketToLibrary, LibraryID: strconv.Itoa(run.LibraryID)},
		Since: run.StartedAt,
		Limit: run.Result.New,
	}, true
}

// dispatch delivers a message with a payload for everyone at once and queues
// one whose payload, or whether to send it, depends on the recipient.
func (s *Server) dispatch(m *abs.SocketMessage) {
	recipients := s.recipients(m.To)
	if len(recipients) == 0 {
		return
	}
	if len(m.Data) > 0 && len(m.ContentIDs) == 0 {
		for _, rc := range recipients {
			_ = rc.sock.Emit(m.Event, m.Data)
		}
		return
	}
	if m.Event == eventUserUpdated && !s.coalesceUserUpdated(m) {
		return
	}
	select {
	case s.work <- m:
		s.dropping.Store(false)
	default:
		s.dropPending(m)
		// Logged once per overload, not once per event.
		if !s.dropping.Swap(true) {
			slog.Warn("abs socket: event queue full, dropping events", "component", "audiobooks", "event", m.Event)
		}
	}
}

// coalesceUserUpdated folds m into the user's queued user_updated, if any,
// and reports whether m still needs queueing.
func (s *Server) coalesceUserUpdated(m *abs.SocketMessage) bool {
	key := principalKey(m.To.UserID, m.To.ProfileID)
	s.mu.Lock()
	defer s.mu.Unlock()
	pending, ok := s.pendingUser[key]
	if !ok {
		s.pendingUser[key] = m
		return true
	}
	// A change that names no book sends the object unconditionally.
	if len(pending.ContentIDs) == 0 || len(m.ContentIDs) == 0 {
		pending.ContentIDs = nil
	} else {
		pending.ContentIDs = append(pending.ContentIDs, m.ContentIDs...)
	}
	return false
}

func (s *Server) dropPending(m *abs.SocketMessage) {
	if m.Event != eventUserUpdated {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingUser[principalKey(m.To.UserID, m.To.ProfileID)] == m {
		delete(s.pendingUser, principalKey(m.To.UserID, m.To.ProfileID))
	}
}

// runWork builds queued messages, once per recipient user.
func (s *Server) runWork() {
	for {
		select {
		case <-s.quit:
			return
		case m := <-s.work:
			s.dropPending(m)
			s.deliverBuilt(m)
		}
	}
}

func (s *Server) deliverBuilt(m *abs.SocketMessage) {
	byUser := map[string][]recipient{}
	var order []string
	for _, rc := range s.recipients(m.To) {
		key := principalKey(rc.p.UserID, rc.p.ProfileID)
		if _, seen := byUser[key]; !seen {
			order = append(order, key)
		}
		byUser[key] = append(byUser[key], rc)
	}
	for _, key := range order {
		if s.closed() {
			return
		}
		sockets := byUser[key]
		ctx, cancel := s.opContext(context.Background(), buildTimeout)
		payload, ok := s.backend.SocketPayload(ctx, *sockets[0].p, *m)
		cancel()
		if !ok || s.closed() {
			continue
		}
		for _, rc := range sockets {
			_ = rc.sock.Emit(m.Event, payload)
		}
	}
}

// recipient is an authenticated socket and the user it acts as.
type recipient struct {
	sock *socket.Socket
	p    *abs.SocketPrincipal
}

// recipients returns this server's authenticated sockets the audience names.
func (s *Server) recipients(to abs.SocketAudience) []recipient {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []recipient
	for _, c := range s.clients {
		p := c.principal
		if p == nil {
			continue
		}
		switch to.Kind {
		case abs.SocketToPrincipal:
			if p.UserID != to.UserID || p.ProfileID != to.ProfileID {
				continue
			}
		case abs.SocketToAdmins:
			if !p.Admin {
				continue
			}
		case abs.SocketToLibrary:
			if !p.MayOpenLibrary(to.LibraryID) {
				continue
			}
		case abs.SocketToAll:
		default:
			continue
		}
		out = append(out, recipient{sock: c.sock, p: p})
	}
	return out
}

func (s *Server) hasUsers() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.clients {
		if c.principal != nil {
			return true
		}
	}
	return false
}

func principalKey(userID, profileID string) string { return userID + "/" + profileID }

// ---------------------------------------------------------------------------
// Users online
// ---------------------------------------------------------------------------

// localUsersLocked lists the users with an authenticated socket on this
// server. The caller holds s.mu.
func (s *Server) localUsersLocked() []onlineUser {
	index := map[string]int{}
	var out []onlineUser
	for _, c := range s.clients {
		if c.principal == nil {
			continue
		}
		key := principalKey(c.principal.UserID, c.principal.ProfileID)
		if i, ok := index[key]; ok {
			out[i].Connections++
			continue
		}
		index[key] = len(out)
		out = append(out, onlineUser{Key: key, User: c.principal.Public, Connections: 1})
	}
	return out
}

// usersOnline is SocketAuthority.getUsersOnline across every server: each
// user once, with its socket count.
func (s *Server) usersOnline() []map[string]any {
	s.mu.Lock()
	all := s.localUsersLocked()
	cutoff := time.Now().Add(-3 * s.presenceIv)
	for source, r := range s.remote {
		if r.at.Before(cutoff) {
			delete(s.remote, source)
			continue
		}
		all = append(all, r.users...)
	}
	s.mu.Unlock()

	index := map[string]int{}
	var merged []onlineUser
	for _, u := range all {
		if i, ok := index[u.Key]; ok {
			merged[i].Connections += u.Connections
			continue
		}
		index[u.Key] = len(merged)
		merged = append(merged, u)
	}
	out := make([]map[string]any, 0, len(merged))
	for _, u := range merged {
		out = append(out, map[string]any{
			"id": u.User.ID, "username": u.User.Username, "type": u.User.Type, "session": u.User.Session,
			"lastSeen": u.User.LastSeen, "createdAt": u.User.CreatedAt, "connections": u.Connections,
		})
	}
	return out
}

// notifyPresenceChanged publishes presence immediately when outside the
// coalesce window (preserving ordering before user_online/user_offline on
// normal connects), and otherwise schedules a single coalesced flush in
// heartbeat so reconnect storms stay O(N) instead of O(N^2).
func (s *Server) notifyPresenceChanged() {
	s.mu.Lock()
	if time.Since(s.presenceLast) >= presenceCoalesceWindow {
		s.presenceLast = time.Now()
		s.presenceDirty = false
		s.mu.Unlock()
		s.publishPresence()
		return
	}
	s.presenceDirty = true
	s.mu.Unlock()
	select {
	case s.presenceCh <- struct{}{}:
	default:
	}
}

// publishPresence shares the users online on this server with the others.
// A server with none publishes only to retract an earlier list.
func (s *Server) publishPresence() {
	s.mu.Lock()
	users := s.localUsersLocked()
	if len(users) == 0 && !s.presenceShared {
		s.mu.Unlock()
		return
	}
	s.presenceShared = len(users) > 0
	s.presenceLast = time.Now()
	s.presenceDirty = false
	s.mu.Unlock()
	ctx, cancel := s.opContext(context.Background(), publishTimeout)
	defer cancel()
	if users == nil {
		users = []onlineUser{}
	}
	_ = s.hub.PublishJSON(ctx, events.ChannelAudiobookshelf, hubPresence, users, events.PublishOptions{V2Only: true})
}

// storePresence records another server's users online.
func (s *Server) storePresence(env events.Envelope) {
	if env.SourceID == "" || env.SourceID == s.hub.SourceID() {
		return
	}
	var users []onlineUser
	if json.Unmarshal(env.Data, &users) != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(users) == 0 {
		delete(s.remote, env.SourceID)
		return
	}
	s.remote[env.SourceID] = remotePresence{users: users, at: time.Now()}
}

// heartbeat republishes this server's users online, so the others keep
// them, and forgets them when this server stops.
func (s *Server) heartbeat() {
	ticker := time.NewTicker(s.presenceIv)
	defer ticker.Stop()
	var coalesce *time.Timer
	var coalesceC <-chan time.Time
	defer func() {
		if coalesce != nil {
			coalesce.Stop()
		}
	}()
	for {
		select {
		case <-s.quit:
			return
		case <-s.presenceCh:
			if coalesce == nil {
				coalesce = time.NewTimer(presenceCoalesceWindow)
				coalesceC = coalesce.C
			}
		case <-coalesceC:
			coalesce = nil
			coalesceC = nil
			s.mu.Lock()
			dirty := s.presenceDirty
			s.mu.Unlock()
			if dirty {
				s.publishPresence()
			}
		case <-ticker.C:
			s.publishPresence()
		}
	}
}

// recheckAuthority rechecks every signed-in socket each authorityIv.
func (s *Server) recheckAuthority() {
	ticker := time.NewTicker(s.authorityIv)
	defer ticker.Stop()
	for {
		select {
		case <-s.quit:
			return
		case <-ticker.C:
			s.recheckSockets()
		}
	}
}

// recheckSockets refreshes each signed-in socket's principal. A refused
// credential answers auth_failed and drops the socket; a check that could
// not run drops the transport, as a failed sign-in check does, so the client
// reconnects and signs in again.
func (s *Server) recheckSockets() {
	type signedIn struct {
		sock      *socket.Socket
		principal *abs.SocketPrincipal
		clientIP  string
		peerAddr  string
	}
	s.mu.Lock()
	sockets := make([]signedIn, 0, len(s.clients))
	for _, c := range s.clients {
		if c.principal != nil {
			sockets = append(sockets, signedIn{c.sock, c.principal, c.clientIP, c.peerAddr})
		}
	}
	s.mu.Unlock()
	for _, si := range sockets {
		if s.closed() {
			return
		}
		ctx, cancel := s.opContext(s.clientContext(context.Background(), si.clientIP, si.peerAddr), authTimeout)
		p, err := s.backend.RecheckSocket(ctx, *si.principal)
		cancel()
		if s.closed() {
			return
		}
		var refused *abs.SocketAuthError
		switch {
		case errors.As(err, &refused):
			// Keep a principal the socket replaced by signing in again meanwhile.
			s.mu.Lock()
			stillCurrent := s.clients[si.sock.Id()] != nil && s.clients[si.sock.Id()].principal == si.principal
			s.mu.Unlock()
			if !stillCurrent {
				continue
			}
			slog.Debug("abs socket: sign-in no longer valid", "component", "audiobooks", "sid", si.sock.Id(), "reason", refused.Message)
			_ = si.sock.Emit("auth_failed", map[string]any{"message": refused.Message})
			si.sock.Disconnect(true)
		case err != nil:
			s.mu.Lock()
			stillCurrent := s.clients[si.sock.Id()] != nil && s.clients[si.sock.Id()].principal == si.principal
			s.mu.Unlock()
			if !stillCurrent {
				continue
			}
			slog.Warn("abs socket: authority recheck failed", "component", "audiobooks", "sid", si.sock.Id(), "err", err)
			si.sock.Conn().Close(false)
		default:
			s.mu.Lock()
			// Keep a principal the socket replaced by signing in again meanwhile.
			if c := s.clients[si.sock.Id()]; c != nil && c.principal == si.principal {
				c.principal = &p
			}
			s.mu.Unlock()
		}
	}
}

// pickToken extracts the token from the "auth" event: ABS clients send it
// as a string; an object {token} is accepted too.
func pickToken(args []any) string {
	if len(args) == 0 {
		return ""
	}
	switch v := args[0].(type) {
	case string:
		return strings.TrimSpace(v)
	case map[string]any:
		if t, ok := v["token"].(string); ok {
			return strings.TrimSpace(t)
		}
	}
	return ""
}
