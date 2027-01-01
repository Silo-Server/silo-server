package remote

import (
	"context"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type simPlay struct { // one attempt and its player
	id, session, login, content, file string
	channel                           string // instead of content and file
	saved, stopped, shown, paused     bool
	chosen                            bool // by its viewer, not by autoplay
	pos                               float64
	at                                int64
	cmd                               RemoteCommand
}

func (p *simPlay) now(now int64) float64 {
	if p.channel != "" || p.paused || now <= p.at {
		return p.pos
	}
	return p.pos + float64(now-p.at)/1000
}

type simSlot struct {
	login, session string
	expires        int64
}

// simTx answers the queries the room asks.
type simTx struct {
	pgx.Tx
	s *sim
}
type simRow func(...any) error

func (f simRow) Scan(dest ...any) error { return f(dest...) }

type simRows struct {
	pgx.Rows
	rows [][2]string
}

func (r *simRows) Close()     {}
func (r *simRows) Err() error { return nil }
func (r *simRows) Next() bool { return len(r.rows) > 0 }
func (r *simRows) Scan(dest ...any) error {
	*dest[0].(*string), *dest[1].(*string) = r.rows[0][0], r.rows[0][1]
	r.rows = r.rows[1:]
	return nil
}

func (tx simTx) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}
func (tx simTx) Query(_ context.Context, _ string, args ...any) (pgx.Rows, error) { // claimedAttempts
	rows := &simRows{}
	for _, id := range args[0].([]string) {
		if slot := tx.s.slots[id]; slot != nil && slot.session != "" {
			if p := tx.s.plays[slot.session]; p == nil || !p.saved || !p.stopped {
				rows.rows = append(rows.rows, [2]string{id, slot.session})
			}
		}
	}
	return rows, nil
}
func (tx simTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	return simRow(func(dest ...any) error {
		switch {
		case strings.Contains(sql, "a.playback_attempt_id,a.effective_media_file_id"):
			p := tx.s.plays[args[0].(string)]
			if p == nil || !p.saved || p.stopped || p.login != args[3].(string) {
				return pgx.ErrNoRows
			}
			*dest[0].(*string), *dest[1].(*string), *dest[2].(*string) = p.id, p.file, p.content
		case strings.Contains(sql, "last_sample->>'position'"):
			p := tx.s.plays[args[0].(string)]
			if p == nil || !p.saved || !p.stopped {
				return pgx.ErrNoRows
			}
			*dest[0].(**float64) = new(p.pos)
		case strings.Contains(sql, "precise_duration"):
			*dest[0].(*float64) = 3600
		case strings.Contains(sql, "FROM episodes a JOIN episodes b"):
			a, b := args[0].(string), args[1].(string)
			*dest[0].(*bool) = a != b && a[0] == 'e' && b[0] == 'e'
		default:
			panic("unknown query " + sql)
		}
		return nil
	})
}

type simScreen struct {
	name, platform, id, applied string // id in the roster, last control carried out
	direct, channels, tv        bool   // tv plays nothing but channels
	p                           *simPlay
	snap                        Snapshot
	seen                        []RemoteCommand
	sent                        []ResponseRequest
	over                        string   // the viewing its latest channel change named
	back                        *simPlay // what it showed before that
	last, older                 SyncRequest
	stopped                     map[string]bool // viewings a stop reached it for
	silent                      int64
}
type simNamed struct { // a control and its members, or a stop and its sessions
	op    string
	who   map[string]string
	title string
}
type sim struct {
	room            *room
	now             int64
	gen             int
	screens         []*simScreen
	plays           map[string]*simPlay
	slots           map[string]*simSlot
	moves, from     map[string]string // move -> source session, attempt -> operation
	controls, stops []simNamed
	log             func(string, ...any)
}
type simBreach struct{ kind, text string }

var (
	simTitles = []string{"e1", "e2", "e3", "film", "c1", "c2"} // c for channel
	simTicks  = []int64{40, 100, 300, 500, 700, 1000, 2000, 3000, 5000, 8000, 14900, 15000, 20000, 30000, 45000, 90000}
	simStages = []string{commandOffer, commandStart, commandRestore}
)

func simFile(content string) string { return strconv.Itoa(1 + slices.Index(simTitles, content)) }

func (c *simScreen) title(n int) string { // An older app knows no channels.
	if c.tv {
		return simTitles[4+n%2]
	}
	if c.channels {
		return simTitles[n%6]
	}
	return simTitles[n%4]
}
func (p *simPlay) plays(title string) bool { return p.content+p.channel == title }

func breachf(kind, format string, args ...any) { panic(simBreach{kind, fmt.Sprintf(format, args...)}) }

func newSim(saved, tv bool, log func(string, ...any)) *sim {
	s := &sim{room: &room{Devices: map[string]*device{}}, now: 1e6, plays: map[string]*simPlay{}, slots: map[string]*simSlot{}, moves: map[string]string{}, from: map[string]string{}, log: log}
	for name, platform := range map[string]string{"phone": "ios", "attic": platformTVOS, "bed": platformAndroidTV, "den": platformRoku, "wall": platformTVOS} {
		s.screens = append(s.screens, &simScreen{name: name, platform: platform, direct: name == "attic" || name == "den", channels: name != "wall", tv: tv && name != "wall"})
	}
	slices.SortFunc(s.screens, func(a, b *simScreen) int { return strings.Compare(a.name, b.name) })
	first := "e1"
	if tv {
		first = "c1"
	}
	s.open(s.screens[3], first, 60)
	for _, c := range s.screens {
		s.sync(c)
	}
	if saved {
		s.room.Groups = []RemoteGroup{{ID: "g", DeviceIDs: []string{"attic", "bed", "den", "phone", "wall"}}}
	}
	return s
}

// change is Service.change without the connection. An error rolls back.
func (s *sim) change(c *simScreen, register bool, mutate func(pgx.Tx, *room, string) error) error {
	ctx, tx, a := context.Background(), simTx{s: s}, Actor{1, "viewer", c.name}
	r := &room{Revision: s.room.Revision, Devices: map[string]*device{}, Groups: s.room.Groups}
	for id, d := range s.room.Devices {
		r.Devices[id] = new(*d)
	}
	for _, op := range s.room.Operations {
		o := *op
		o.Members, o.Waiting, o.State.Skipped = slices.Clone(op.Members), slices.Clone(op.Waiting), slices.Clone(op.State.Skipped)
		o.Commands, o.Replies = maps.Clone(op.Commands), maps.Clone(op.Replies)
		r.Operations = append(r.Operations, &o)
	}
	if err := r.recoverMoves(ctx, tx, a, s.now); err != nil {
		return err
	}
	r.expire(s.now)
	self, err := s.enter(c, r, register)
	if err != nil {
		return err
	}
	r.Devices[self].Until = max(r.Devices[self].Until, s.now+leaseMS)
	if err := mutate(tx, r, self); err != nil {
		return err
	}
	if r.Revision != s.room.Revision { // reserve
		held := map[string]bool{}
		for _, op := range r.Operations {
			for id, cmd := range op.Commands {
				if cmd.ChannelID != "" {
					s.from[cmd.PlaybackAttemptID] = op.State.ID
					continue
				}
				if held[cmd.PlaybackAttemptID] = true; cmd.PlaybackAttemptID != "" && s.slots[cmd.PlaybackAttemptID] == nil {
					s.slots[cmd.PlaybackAttemptID] = &simSlot{login: r.Devices[id].Login, expires: cmd.ExpiresAtMS}
					s.from[cmd.PlaybackAttemptID] = op.State.ID
				}
			}
		}
		for id, slot := range s.slots {
			if !held[id] && slot.session == "" {
				slot.expires = s.now
			}
		}
		if err := r.history(ctx, tx, a); err != nil {
			panic(err)
		}
	}
	s.checkTakenBack(r, self)
	s.logLeaders(r)
	c.id, s.room, c.snap = self, r, r.snapshot(self, s.now)
	c.seen = append(c.seen, c.snap.Commands...)
	for _, cmd := range c.snap.Commands {
		if cmd.Action == commandStop && cmd.ChannelID != "" {
			if c.stopped == nil {
				c.stopped = map[string]bool{}
			}
			c.stopped[cmd.SessionID] = true
		}
	}
	s.check()
	return nil
}

// checkTakenBack finds a channel that a screen may be opening after the server
// has given up on it, without a stop. A screen that is known to play something
// has said so itself.
func (s *sim) checkTakenBack(r *room, self string) {
	for _, op := range s.room.Operations {
		for id, cmd := range op.Commands {
			d := r.Devices[id]
			if cmd.Action != commandStart && cmd.Action != commandTune || cmd.ChannelID == "" || id == self || d == nil || d.Until <= s.now || d.SessionID != "" && !d.Unconfirmed {
				continue
			}
			if seen := s.room.Devices[id].Seen; seen != nil && seen.SessionID != "" && seen.SessionID != cmd.PlaybackAttemptID {
				continue // Its viewer chose something else.
			}
			now := r.pending(id)
			if now.ID != cmd.ID && now.Action != commandStop && now.Action != commandTune {
				breachf("taken back without a stop", "%s may open %s for %s", id, cmd.ChannelID, op.State.Action)
			}
		}
	}
}

// enter finds the screen in the roster, or adds it.
func (s *sim) enter(c *simScreen, r *room, register bool) (string, error) {
	self := ""
	for id, d := range r.Devices {
		if d.Login == c.name {
			self = id
		}
	}
	if self == "" || r.Devices[self].Until <= s.now {
		if !register {
			return "", ErrNotFound
		}
		r.Revision++
	}
	if self == "" {
		if self = c.name; s.gen >= len(s.screens) {
			self = fmt.Sprint(c.name, s.gen)
		}
		s.gen++
		r.Devices[self] = &device{RemoteDevice: RemoteDevice{ID: self}, Login: c.name}
	}
	return self, nil
}

func (s *sim) logLeaders(r *room) {
	if s.log == nil {
		return
	}
	for id, d := range r.Devices {
		if old := s.room.Devices[id]; d.Leader && (old == nil || !old.Leader || old.title() != d.title()) {
			s.logf("t=%-6d %s leads on %v at %.0f", s.now-1e6, id, d.title(), d.at(s.now).Position)
		}
	}
}

func (s *sim) logf(format string, args ...any) {
	if s.log != nil {
		s.log(format, args...)
	}
}

func (s *sim) check() {
	size, leaders, channel := map[string]int{}, map[string]int{}, map[string]string{}
	for id, d := range s.room.Devices {
		if on, known := channel[d.GroupID]; d.GroupID != "" && known && on != d.ChannelID {
			breachf("two channels in a group", "%q and %q", on, d.ChannelID)
		}
		channel[d.GroupID] = d.ChannelID
		if d.GroupID != "" {
			size[d.GroupID]++
		}
		if d.Leader {
			leaders[d.GroupID]++
		}
		if d.GroupID != "" && d.SessionID == "" || d.GroupID == "" && d.Leader {
			breachf("odd member", "%s %+v", id, d.RemoteDevice)
		}
	}
	for g, n := range size {
		if n < 2 || leaders[g] != 1 {
			breachf("group shape", "%d members, %d leaders", n, leaders[g])
		}
	}
	for id, d := range s.room.Devices {
		if pending := s.room.outstanding(id); len(d.Opening) > 0 && pending != commandTune && pending != commandStop {
			breachf("waits for no answer", "%s owes %q", id, pending)
		}
	}
	held := map[string]string{}
	for _, op := range s.room.Operations {
		source, _ := op.source()
		for _, id := range op.Members {
			if d := s.room.Devices[id]; op.State.Status == statusPending && op.changingChannel() && id != source && d != nil && d.SessionID != "" && op.Commands[id].ID == "" {
				breachf("a change holds a room of its own", "%s plays %v", id, d.title())
			}
		}
		for id, cmd := range op.Commands {
			if held[id] != "" {
				breachf("two commands", "%s has %s and %s", id, held[id], cmd.Action)
			}
			held[id] = cmd.Action
			if d := s.room.Devices[id]; d != nil && transport(cmd.Action) && (d.SessionID != cmd.SessionID || d.title() != cmd.title()) {
				breachf("control for another player", "%s plays %s, told %s %s at %.0f, same session %v", id, d.ContentID, cmd.Action, cmd.ContentID, cmd.Position, d.SessionID == cmd.SessionID)
			}
		}
	}
	for op, source := range s.moves {
		n := 0
		for _, c := range s.screens {
			if c.p != nil && c.p.shown && (c.p.session == source || s.from[c.p.id] == op) {
				n++
			}
		}
		if n > 1 {
			breachf("move plays twice", "")
		}
	}
}

func (s *sim) open(c *simScreen, content string, pos float64) {
	s.stop(c)
	c.over, c.back = "", nil
	c.p = &simPlay{id: uuid.NewString(), session: uuid.NewString(), login: c.name, content: content, file: simFile(content), saved: true, shown: true, pos: pos, at: s.now}
	if content[0] == 'c' {
		c.p.content, c.p.file, c.p.channel, c.p.pos = "", "", content, 0
	}
	s.plays[c.p.session] = c.p
}
func (s *sim) stop(c *simScreen) {
	if p := c.p; p != nil {
		if p.pos, p.stopped = p.now(s.now), true; !p.saved { // The claim returns to the command.
			s.slots[p.id].session = ""
			delete(s.plays, p.session)
		}
	}
	c.p, c.applied = nil, ""
}

func (s *sim) sync(c *simScreen) {
	req := SyncRequest{Name: c.name, Platform: c.platform, Revision: c.snap.Revision}
	if p := c.p; p != nil && p.shown {
		req.SessionID, req.ContentID, req.Position, req.Paused = p.session, p.content, p.now(s.now), p.paused
		req.ChannelID = p.channel
	}
	c.last, c.older = req, c.last
	s.send(c, req)
}

func (s *sim) send(c *simScreen, req SyncRequest) {
	if err := s.change(c, true, func(tx pgx.Tx, r *room, self string) error {
		d := r.Devices[self]
		d.Platform, d.Name, d.Direct, d.Channels = req.Platform, req.Name, c.direct, c.channels
		return r.report(context.Background(), tx, Actor{1, "viewer", c.name}, d, req, s.now)
	}); err != nil {
		breachf("sync refused", "%s: %v", c.name, err)
	}
}

// respond is Service.Respond.
func (s *sim) respond(c *simScreen, req ResponseRequest) error {
	ctx, a, control := context.Background(), Actor{1, "viewer", c.name}, ""
	err := s.change(c, false, func(tx pgx.Tx, r *room, self string) error {
		for _, op := range r.Operations {
			cmd := op.Commands[self]
			if cmd.ID != req.CommandID {
				continue
			}
			if transport(cmd.Action) && req.Result == resultApplied {
				control = op.State.ID
			}
			if req.Result == resultReady && cmd.Action == commandOffer {
				return r.acceptOffer(ctx, tx, a, op, self, req, s.now, allowance{})
			}
			if cmd.ChannelID != "" {
				continue
			}
			if (req.Result == statusFailed || req.Result == resultDeclined) && cmd.PlaybackAttemptID != "" {
				if err := canAbandon(ctx, tx, a, cmd); err != nil {
					return err
				}
			}
			if req.Result == resultStarted {
				if _, attempt, err := playbackFor(ctx, tx, a, req.SessionID, cmd.ContentID); err != nil || attempt != cmd.PlaybackAttemptID {
					return ErrConflict
				}
			}
			if old := s.plays[cmd.SessionID]; req.Result == resultEnded && (old == nil || !old.stopped) {
				return ErrConflict
			}
		}
		return r.respond(self, req, req.SessionID, s.now)
	})
	if s.logf("t=%-6d %s answers %s: %v", s.now-1e6, c.name, req.Result, err); err == nil && control != "" {
		c.applied = control
	}
	return err
}
func (s *sim) reply(c *simScreen, cmd RemoteCommand, result string) { _ = s.answer(c, cmd, result) }

func (s *sim) answer(c *simScreen, cmd RemoteCommand, result string) error {
	req := ResponseRequest{CommandID: cmd.ID, Result: result}
	if result == resultStarted {
		req.SessionID = c.p.session
	}
	err := s.respond(c, req)
	if err == nil {
		c.sent = append(c.sent, req)
	}
	return err
}

// act carries out a command. Modes 0 to 5 do it properly, 9 not at all.
func (s *sim) act(c *simScreen, cmd RemoteCommand, mode int) {
	p := c.p
	if mode == 9 || cmd.ExpiresAtMS <= s.now || slices.ContainsFunc(c.sent, func(r ResponseRequest) bool { return r.CommandID == cmd.ID }) {
		return
	}
	s.logf("t=%-6d %s gets %s for %s", s.now-1e6, c.name, cmd.Action, cmd.OperationAction)
	slot := s.slots[cmd.PlaybackAttemptID]
	opens := slot != nil || cmd.ChannelID != "" && cmd.PlaybackAttemptID != ""
	switch {
	case opens && p != nil && p.id == cmd.PlaybackAttemptID:
		if p.shown {
			s.reply(c, cmd, resultStarted) // The first answer was lost.
		}
	case slices.Contains(simStages, cmd.Action) && p != nil, transport(cmd.Action) && mode > 5 && p != nil && p.session == cmd.SessionID, !transport(cmd.Action) && cmd.Action != commandTune && mode > 5:
		if cmd.Action == commandOffer || cmd.Action == commandStart && cmd.OperationAction == actionAdd {
			s.reply(c, cmd, resultDeclined)
		} else {
			s.reply(c, cmd, statusFailed)
		}
	case cmd.Action == commandOffer:
		s.reply(c, cmd, resultReady)
	case cmd.Action == commandTune:
		s.retune(c, cmd, mode)
	case opens:
		s.load(c, cmd, slot, mode)
	case cmd.Action == commandYield || cmd.Action == commandStop:
		if p != nil && p.session != cmd.SessionID && c.over != cmd.SessionID {
			return
		}
		if s.stop(c); cmd.ChannelID == "" && s.plays[cmd.SessionID] == nil {
			s.reply(c, cmd, statusFailed)
		} else {
			s.reply(c, cmd, resultEnded)
		}
	case p != nil && p.session == cmd.SessionID:
		pos, at, paused := p.pos, p.at, p.paused
		if p.pos, p.at, p.paused = cmd.Position, cmd.ExecuteAtMS, cmd.Paused; s.answer(c, cmd, resultApplied) != nil {
			p.pos, p.at, p.paused = pos, at, paused
		}
	}
}

// told reports whether the newest snapshot still holds a command.
func (c *simScreen) told(cmd RemoteCommand) bool {
	return slices.ContainsFunc(c.snap.Commands, func(now RemoteCommand) bool { return now.ID == cmd.ID })
}

// retune changes channel for the group. A screen takes the command for what it
// plays and for what its last change named. Modes 4 and 5 are refused, and it
// goes back to the channel it showed or plays nothing.
func (s *sim) retune(c *simScreen, cmd RemoteCommand, mode int) {
	if !c.told(cmd) {
		return // Replaced.
	}
	if c.over != cmd.SessionID && (c.p == nil || c.p.session != cmd.SessionID) {
		s.reply(c, cmd, statusFailed)
		return
	}
	if c.over = cmd.SessionID; c.p != nil && c.p.shown {
		c.back = c.p
	}
	req := ResponseRequest{CommandID: cmd.ID, Result: statusFailed, Reason: reasonChannel}
	s.stop(c)
	switch {
	case mode == 4 && c.back != nil:
		again := *c.back
		again.stopped = false
		c.p, s.plays[again.session], req.SessionID = &again, &again, again.session
	case mode == 4, mode == 5:
	default:
		s.load(c, cmd, nil, mode)
		return
	}
	if s.respond(c, req) == nil {
		c.sent = append(c.sent, req)
	}
}

// load opens the player for a start. It shows its first frame later.
func (s *sim) load(c *simScreen, cmd RemoteCommand, slot *simSlot, mode int) {
	if c.stopped[cmd.PlaybackAttemptID] {
		return
	}
	if cmd.ChannelID != "" {
		id := cmd.PlaybackAttemptID
		c.p = &simPlay{id: id, session: id, login: c.name, channel: cmd.ChannelID, saved: true, at: s.now, cmd: cmd}
		s.plays[id] = c.p
		return
	}
	if slot.login != c.name || slot.expires <= s.now || slot.session != "" {
		s.reply(c, cmd, statusFailed)
		return
	}
	c.p = &simPlay{id: cmd.PlaybackAttemptID, session: uuid.NewString(), login: c.name, content: cmd.ContentID, file: cmd.FileID, saved: mode != 5, pos: cmd.Position, at: s.now, paused: cmd.Paused, cmd: cmd}
	slot.session, s.plays[c.p.session] = c.p.session, c.p
	for _, other := range s.screens { // The group goes where that viewer went.
		if o := other.p; o != nil && o != c.p && o.chosen && o.content == cmd.ContentID && cmd.OperationAction == actionNext {
			c.p.chosen = true
		}
	}
}

// show presents a player that was loading. In mode 8 its answer is lost.
func (s *sim) show(c *simScreen, mode int) {
	p := c.p
	if p == nil || p.shown {
		return
	}
	if c.stopped[p.session] {
		s.stop(c) // Told while it was opening. Nothing less ends a channel.
		return
	}
	if mode == 9 {
		s.stop(c)
		s.reply(c, p.cmd, statusFailed)
		return
	}
	p.shown, p.saved, p.at = true, true, s.now
	if s.logf("t=%-6d %s shows %s at %.0f", s.now-1e6, c.name, p.content, p.pos); mode != 8 {
		s.reply(c, p.cmd, resultStarted)
	}
}

// operate is Service.Operate.
func (s *sim) operate(c *simScreen, req OperationRequest) {
	named := simNamed{op: req.ID, who: map[string]string{}}
	err := s.change(c, false, func(tx pgx.Tx, r *room, self string) error {
		if req.Action == actionRemove || req.Action == actionStopAll || req.Action == actionTune {
			if err := r.findAdmitted(context.Background(), tx, Actor{1, "viewer", c.name}); err != nil {
				return err
			}
		}
		if err := r.operate(self, req, s.now); err != nil {
			return err
		}
		if req.Action == actionLaunch {
			return nil
		}
		// Nothing but the screen itself knows whether it still plays a channel.
		if p := s.plays[req.SessionID]; r.Devices[req.SourceID].ChannelID == "" && (p == nil || p.stopped) {
			return ErrConflict
		}
		op := r.Operations[len(r.Operations)-1]
		named.title = r.Devices[req.SourceID].ContentID + r.Devices[req.SourceID].ChannelID
		for _, id := range slices.Concat(op.Members, req.TargetIDs) {
			if transport(req.Action) || r.outstanding(id) == commandStop {
				named.who[id] = r.Devices[id].SessionID
			}
			if req.Action == actionStopAll || req.Action == actionRemove && slices.Contains(req.TargetIDs, id) {
				if slices.Contains(simStages, r.outstanding(id)) {
					breachf("stopped screen would start", "%s", id)
				}
			}
		}
		return nil
	})
	s.logf("t=%-6d %s from %s to %v: %v", s.now-1e6, req.Action, req.SourceID, req.TargetIDs, err)
	switch {
	case err != nil:
	case req.Action == actionMove:
		s.moves[req.ID] = req.SessionID
	case transport(req.Action):
		s.controls = append(s.controls, named)
	case req.Action != actionAdd && req.Action != actionLaunch && req.Action != actionTune:
		s.stops = append(s.stops, named)
	}
}

type simEvent struct{ kind, a, b, c, d int }

func (s *sim) run(e simEvent) {
	c := s.screens[e.a]
	viewer := e.kind >= 84 && e.kind < 89
	if e.kind >= 18 && !viewer && c.silent > s.now {
		return
	}
	switch k := e.kind; {
	case k < 18:
		n := len(simTicks)
		if e.d%4 > 0 {
			n = 9
		}
		if e.d%12 == 0 {
			s.wait()
			return
		}
		s.now += simTicks[e.b%n]
	case k < 40:
		s.sync(c)
	case k < 65:
		if s.sync(c); len(c.snap.Commands) > 0 {
			s.act(c, c.snap.Commands[e.b%len(c.snap.Commands)], e.c)
		}
	case k < 68: // Late.
		if len(c.seen) > 0 {
			s.act(c, c.seen[e.b%len(c.seen)], e.c)
		}
	case k < 70 && e.c%2 == 1: // A sync that was overtaken.
		if c.older.ChannelID != "" {
			s.send(c, c.older)
		}
	case k < 70: // Twice.
		if len(c.sent) > 0 {
			_ = s.respond(c, c.sent[e.b%len(c.sent)])
		}
	case k < 84:
		s.request(c, e)
	case viewer:
		p := c.p
		s.logf("t=%-6d viewer of %s: %d", s.now-1e6, c.name, e.c%5)
		switch n := e.c % 5; {
		case n == 0:
			s.stop(c)
		case n == 4:
			s.open(c, c.title(e.b), float64(e.d%3000))
			c.p.chosen = true
		case p != nil && p.shown && n == 1:
			s.open(c, p.content+p.channel, p.now(s.now))
			c.p.chosen = true
		case p != nil && p.shown && p.content != "" && p.content < "e3":
			s.open(c, simTitles[slices.Index(simTitles, p.content)+1], 0)
		}
	case k < 90:
		c.silent = s.now + simTicks[8+e.b%8]
	case k < 95:
		s.everybody(e.b % 7)
	default:
		s.show(c, e.c)
	}
}

// wait lets a start run out while the screens that are awake go on reporting.
func (s *sim) wait() {
	for range startupMS / commandMS {
		s.now += commandMS
		for _, c := range s.screens {
			if c.silent <= s.now {
				s.sync(c)
			}
		}
	}
}

// everybody answers properly, except one.
func (s *sim) everybody(but int) {
	for n, c := range s.screens {
		if n == but || c.silent > s.now {
			continue
		}
		for range 2 {
			s.sync(c)
			for _, cmd := range c.snap.Commands {
				s.act(c, cmd, 0)
			}
			s.show(c, 0)
		}
	}
}

func (s *sim) request(c *simScreen, e simEvent) {
	var playing, idle, known []string
	for _, id := range slices.Sorted(maps.Keys(s.room.Devices)) {
		if d := s.room.Devices[id]; d.SessionID != "" && (c.channels || d.ChannelID == "") {
			playing = append(playing, id)
		} else {
			idle = append(idle, id)
		}
		if s.room.Devices[id].SessionID != "" || s.room.busy(id) {
			known = append(known, id)
		}
	}
	if len(idle) > 0 && e.d%9 == 8 {
		title := c.title(e.b)
		req := OperationRequest{ID: uuid.NewString(), Action: actionLaunch, TargetIDs: []string{idle[e.d%len(idle)]}, ContentID: title, FileID: simFile(title), Position: new(float64(e.d % 3000))}
		if title[0] == 'c' {
			req.ContentID, req.FileID, req.Position, req.ChannelID = "", "", nil, title
		}
		s.operate(c, req)
		return
	}
	if len(playing) == 0 {
		return
	}
	if d := s.room.Devices[playing[e.b%len(playing)]]; d.ChannelID != "" && e.d%3 == 0 {
		s.operate(c, OperationRequest{ID: uuid.NewString(), Action: actionTune, SourceID: d.ID, SessionID: d.SessionID, ChannelID: simTitles[4+e.d%2]})
		return
	}
	src := s.room.Devices[playing[e.b%len(playing)]]
	req := OperationRequest{ID: uuid.NewString(), SourceID: src.ID, SessionID: src.SessionID}
	req.Action = []string{actionAdd, actionAdd, actionAdd, actionRemove, actionRemove, []string{actionMove, actionOnly}[e.d%2], actionStopAll, actionPlay, actionPause, actionSeek}[e.c]
	from, n := map[string][]string{actionAdd: idle, actionMove: idle, actionRemove: known, actionOnly: s.room.groupMembers(src)}[req.Action], 1
	if req.Action == actionAdd || req.Action == actionRemove {
		n += e.d % 3
	}
	for i := range min(n, len(from)) {
		req.TargetIDs = append(req.TargetIDs, from[(e.d/7+i)%len(from)])
	}
	if req.Action == actionSeek {
		req.Position = new(float64(e.d % 3000))
	}
	s.operate(c, req)
}

// quiet lets every screen answer for a while and checks what is left.
func (s *sim) quiet() {
	s.logf("---- quiet")
	for _, c := range s.screens {
		c.silent = 0
	}
	for _, ms := range []int64{300, 700, 700, 700, 1000, 3000, 5000, 5000, 700, 5000, 700, 1000} {
		s.everybody(-1)
		s.now += ms
	}
	s.everybody(-1)
	s.checkSettled()
	lead := map[string]*simScreen{}
	for _, c := range s.screens {
		d := s.room.Devices[c.id]
		if d.Leader {
			lead[d.GroupID] = c
		}
		if d.Unconfirmed || c.p == nil && d.SessionID != "" || c.p != nil && c.p.session != d.SessionID {
			breachf("wrong roster", "%s %+v", c.id, d)
		}
	}
	for group, l := range lead {
		s.checkAgreement(group, l)
	}
	for range 2 { // Followers correct themselves and report.
		for _, c := range s.screens {
			if l := lead[s.room.Devices[c.id].GroupID]; l != nil && c.p != nil && c.p.channel == "" && c.p.content == l.p.content {
				c.p.pos, c.p.at, c.p.paused = l.p.now(s.now), s.now, l.p.paused
			}
		}
		s.everybody(-1)
		s.now += 700
	}
	for _, d := range s.room.Devices {
		for _, tv := range s.room.Devices {
			if d.Leader && !d.isTV() && tv.isTV() && tv.GroupID == d.GroupID && d.ChannelID == "" && tv.ContentID == d.ContentID {
				breachf("phone leads a TV in step", "%s", tv.ID)
			}
		}
	}
}

// checkSettled finds requests that never end, and stops that did not work.
func (s *sim) checkSettled() {
	failed := map[string]bool{}
	for _, op := range s.room.Operations {
		failed[op.State.ID] = op.State.Status == statusFailed
		for id, cmd := range op.Commands {
			if s.room.Devices[id] != nil { // One that came back under a new ID cannot answer.
				breachf("pending after quiet", "%s: %s owes %s", op.State.Action, id, cmd.Action)
			}
		}
		if op.State.Status == statusPending && len(op.Commands) == 0 {
			breachf("pending after quiet", "%s", op.State.Action)
		}
	}
	excused := map[string]bool{}
	for _, op := range s.room.Operations { // The server's own stop for a start it gave up on.
		if op.Owner == "" && failed[op.State.ID] {
			excused[op.Request.SessionID] = true
		}
	}
	for _, stop := range s.stops {
		for _, session := range stop.who {
			excused[session] = excused[session] || failed[stop.op]
		}
	}
	for _, stop := range s.stops {
		for id, session := range stop.who {
			if p := s.plays[session]; p != nil && !p.stopped && !excused[session] {
				breachf("stopped screen still plays", "%s", id)
			}
		}
	}
}

// checkAgreement compares the screens that carried out the last control of a
// group with its leader.
func (s *sim) checkAgreement(group string, l *simScreen) {
	in := func(id string) bool { d := s.room.Devices[id]; return d != nil && d.GroupID == group }
	last := -1
	for n, control := range s.controls {
		if slices.ContainsFunc(slices.Collect(maps.Keys(control.who)), in) {
			last = n
		}
	}
	if last < 0 || l.p.chosen || !l.p.plays(s.controls[last].title) {
		return
	}
	for _, c := range s.screens {
		if !in(c.id) || c.applied != s.controls[last].op || c.p.content != l.p.content || c.p.channel != l.p.channel {
			continue
		}
		if c.p.paused != l.p.paused || math.Abs(c.p.now(s.now)-l.p.now(s.now)) > 2.5 {
			breachf("disagrees with leader", "%s paused %v at %.0f, %s leads paused %v at %.0f", c.id, c.p.paused, c.p.now(s.now), l.name, l.p.paused, l.p.now(s.now))
		}
	}
}

func simulate(saved, tv bool, events []simEvent, log func(string, ...any)) (b *simBreach) {
	defer func() {
		switch e := recover().(type) {
		case nil:
		case simBreach:
			b = &e
		default:
			b = &simBreach{"panic", fmt.Sprint(e)}
		}
	}()
	s := newSim(saved, tv, log)
	for _, e := range events {
		s.run(e)
	}
	s.quiet()
	return nil
}

// TestSimulation lets screens and viewers do anything in any order, then
// checks that the group still makes sense. It prints a failure as a short
// sequence. SIM_TIME=60s goes on to seeds beyond the fixed ones.
func TestSimulation(t *testing.T) {
	const fixed = 2000
	length, _ := time.ParseDuration(os.Getenv("SIM_TIME"))
	end := time.Now().Add(length)
	type failure struct {
		seed   uint64
		saved  bool
		events []simEvent
		n      int
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	seeds, steps, found := 0, 0, map[string]*failure{}
	for worker := range 6 {
		wg.Go(func() {
			for seed := uint64(worker); seed < fixed || time.Now().Before(end); seed += 6 {
				rng := rand.New(rand.NewPCG(seed, 7))
				events := make([]simEvent, 10+rng.IntN(110))
				for n := range events {
					events[n] = simEvent{rng.IntN(100), rng.IntN(5), rng.IntN(1 << 16), rng.IntN(10), rng.IntN(1 << 16)}
				}
				b := simulate(seed%2 == 0, seed%4 > 1, events, nil)
				mu.Lock()
				seeds, steps = seeds+1, steps+len(events)
				if b != nil {
					if f := found[b.kind]; f == nil || len(events) < len(f.events) {
						found[b.kind] = &failure{seed: seed, saved: seed%2 == 0, events: events}
					}
					found[b.kind].n++
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	t.Logf("%d seeds, %d steps", seeds, steps)
	for kind, f := range found {
		again := func(events []simEvent, tries int, log func(string, ...any)) *simBreach {
			for range tries { // Map order can hide it.
				if b := simulate(f.saved, f.seed%4 > 1, events, log); b != nil && b.kind == kind {
					return b
				}
			}
			return nil
		}
		for size := len(f.events) / 2; size > 0; size /= 2 {
			for at := 0; at+size <= len(f.events); {
				if shorter := slices.Concat(f.events[:at], f.events[at+size:]); again(shorter, 20, nil) != nil {
					f.events = shorter
				} else {
					at += size
				}
			}
		}
		for range 100 {
			var lines []string
			if b := again(f.events, 1, func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }); b != nil {
				t.Errorf("seed %d, %s: %s\n%s", f.seed, kind, b.text, strings.Join(lines, "\n"))
				break
			}
		}
	}
}
