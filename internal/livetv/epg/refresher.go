package epg

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// GuideReader opens a guide source's document. *Opener is the one the
// server uses.
type GuideReader interface {
	Open(ctx context.Context, cfg livetv.GuideSourceConfig) (io.ReadCloser, error)
}

// Refresher is livetv.GuideRefresher: one guide source's refresh end to
// end. A refresh that fails at any step before publication leaves the
// source's published programs as they were, and records why as a code.
type Refresher struct {
	Store     *Store
	Publisher *Publisher
	Parser    *Parser
	Reader    GuideReader
	Logger    *slog.Logger
	// Now is the refresher's clock; time.Now unless a test sets it.
	Now func() time.Time
	// matched, in a test, runs between a match and the write of it.
	matched func()

	// bodies are each source's last document, to know whether a read of it
	// the parse gave up on (a file on a mount that hangs) is still running:
	// while one is, the source is not read again, so at most one stuck read
	// and its buffer are outstanding a source.
	bodies sync.Map // guide source id → *trackedBody
}

// trackedBody counts the reads running on a document.
type trackedBody struct {
	io.ReadCloser
	reading atomic.Int32
}

func (b *trackedBody) Read(p []byte) (int, error) {
	b.reading.Add(1)
	defer b.reading.Add(-1)
	return b.ReadCloser.Read(p)
}

// stuck reports whether a read of the source's last document has not
// returned.
func (r *Refresher) stuck(guideSourceID string) bool {
	last, _ := r.bodies.Load(guideSourceID)
	body, ok := last.(*trackedBody)
	return ok && body.reading.Load() > 0
}

var _ livetv.GuideRefresher = (*Refresher)(nil)

// Report is what one refresh read, kept, left out and wrote: the counts the
// refresh logs, and nothing of the document.
type Report struct {
	Stats livetv.GuideStats
	Skips map[SkipReason]int
	// Kept are the programs collected for publication; Unmapped those of a
	// guide channel no lineup channel maps to, and OutOfWindow those
	// outside the window a publication keeps.
	Kept, Unmapped, OutOfWindow int
	Mappings                    map[livetv.GuideMatch]int
	Published                   livetv.PublishResult
	ParseTime                   time.Duration
}

// Refresh is livetv.GuideRefresher.Refresh.
func (r *Refresher) Refresh(ctx context.Context, guideSourceID string, force bool) (livetv.PublishResult, error) {
	report, err := r.RefreshReport(ctx, guideSourceID, force)
	return report.Published, err
}

// RefreshReport is Refresh that also answers its counts. A failure to read
// the document is a *livetv.RefreshError with its code, and so is one to
// store what it said (livetv.FailureStoreFailed). A refresh that
// finds its source saved by an administrator while it read (a new address)
// reads it again once, at the new generation. A forced refresh (an
// administrator's, for this read only) is published past the shrink gate
// (livetv.ShouldHoldGuide). One whose lineup changed while it read
// (errLineupMoved) is read again once too.
func (r *Refresher) RefreshReport(ctx context.Context, guideSourceID string, force bool) (Report, error) {
	report, err := r.refreshOnce(ctx, guideSourceID, force, false)
	if errors.Is(err, livetv.ErrStale) {
		report, err = r.refreshOnce(ctx, guideSourceID, force, true)
	}
	return report, err
}

// errLineupMoved is a lineup that changed while the document was read, so that
// a channel now has a guide channel whose programs were left out.
var errLineupMoved = fmt.Errorf("%w: the lineup changed while the guide was read", livetv.ErrStale)

// refreshOnce is one read of the source; again says it is the second, which
// publishes what it has.
func (r *Refresher) refreshOnce(ctx context.Context, guideSourceID string, force, again bool) (Report, error) {
	var report Report
	source, err := r.Store.GetGuideSource(ctx, guideSourceID)
	if err != nil {
		return report, err
	}
	config, generation, err := r.Store.Config(ctx, guideSourceID)
	if err != nil {
		// If even the config could not be read, the only generation we
		// can safely mark failed is the one we just saw.
		generation = source.ConfigGeneration
		if errors.Is(err, livetv.ErrNotFound) {
			err = &livetv.RefreshError{Code: livetv.FailureFileNotFound}
		}
	} else {
		report, err = r.refreshConfig(ctx, source, generation, config, force, again)
	}
	if _, held := errors.AsType[*livetv.HeldError](err); held || err == nil || errors.Is(err, livetv.ErrNotFound) || errors.Is(err, livetv.ErrStale) {
		return report, err
	}
	if ctx.Err() != nil {
		// Shutdown or cancellation tells us nothing about the source.
		return report, ctx.Err()
	}
	failure, coded := errors.AsType[*livetv.RefreshError](err)
	if !coded {
		r.logger().WarnContext(ctx, "a guide refresh could not store what it read", "component", "tv", "guide_source_id", guideSourceID, "error", err)
		failure = &livetv.RefreshError{Code: livetv.FailureStoreFailed}
	}
	if err := r.Store.recordFailure(ctx, guideSourceID, generation, failure.Code); err != nil {
		if errors.Is(err, livetv.ErrStale) {
			return report, err
		}
		r.logger().WarnContext(ctx, "a guide refresh's failure was not recorded", "component", "tv", "guide_source_id", guideSourceID, "error", err)
	}
	return report, failure
}

func (r *Refresher) refreshConfig(ctx context.Context, source livetv.GuideSource, generation int64, config livetv.GuideSourceConfig,
	force, again bool) (Report, error) {
	var report Report
	guideSourceID := source.ID
	fail := func(err error) (Report, error) {
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
		code := FailureCode(err)
		reason := code
		if refusal, ok := errors.AsType[*RefusedError](err); ok {
			reason = refusal.Reason
		}
		r.logger().InfoContext(ctx, "guide refresh failed; the published guide is kept", "component", "tv",
			"guide_source_id", guideSourceID, "failure", code, "reason", reason)
		return report, &livetv.RefreshError{Code: code}
	}
	// The lineup as it is before the read, to tell which programs to keep
	// while reading; it is read again for the matching itself.
	mappable, err := r.Store.mappable(ctx, guideSourceID)
	if err != nil {
		return report, err
	}
	if r.stuck(guideSourceID) {
		return fail(&livetv.RefreshError{Code: livetv.FailureUnreachable})
	}
	opened, err := r.Reader.Open(ctx, config)
	if err != nil {
		return fail(err)
	}
	body := &trackedBody{ReadCloser: opened}
	r.bodies.Store(guideSourceID, body)
	now := r.now()
	collect := newCollector(guideSourceID, mappable, now)
	started := time.Now()
	report.Stats, report.Skips, err = r.Parser.ParseCounted(ctx, body, collect)
	report.ParseTime = time.Since(started)
	_ = body.Close()
	if err != nil {
		return fail(err)
	}
	if report.Stats.Channels == 0 {
		return fail(&livetv.RefreshError{Code: livetv.FailureNoChannels})
	}
	// Check coverage across the whole document, before matching or
	// writing anything. A week old copy may have exactly the same counts.
	expired := report.Stats.Programs > 0 && !collect.coverageEnd.After(now)
	if err := r.gate(ctx, guideSourceID, generation, report.Stats, expired, force, now); err != nil {
		return report, err
	}
	missing, kept, err := r.match(ctx, source, generation, collect, again, &report)
	if err != nil {
		return report, err
	}
	var covered coverage
	report.Published, covered, err = r.Publisher.publish(ctx, guideSourceID, generation, collect.drain, func(m mappedChannel) bool {
		_, left := collect.leftOut[m.key]
		return left || kept[m.id]
	})
	if err != nil {
		return report, err
	}
	early := source.NextEarly(covered.runOut(), now)
	if err := r.Store.RecordPublished(ctx, guideSourceID, generation, report.Stats, report.Published, early, missing); err != nil {
		return report, err
	}
	r.logger().InfoContext(ctx, "guide refreshed", "component", "tv", "guide_source_id", guideSourceID,
		"channels", report.Stats.Channels, "programs", report.Stats.Programs, "skipped", report.Stats.Skipped, "skips", report.Skips,
		"mappings", report.Mappings,
		"kept", report.Kept, "unmapped", report.Unmapped, "out_of_window", report.OutOfWindow,
		"channels_published", report.Published.Channels, "channels_kept", report.Published.Kept, "channels_lost", report.Published.Lost,
		"channels_gained", report.Published.Gained,
		"capped", report.Published.Capped, "parse_ms", report.ParseTime.Milliseconds())
	return report, nil
}

// match matches the lineup to the document collect read, and records the
// channels it listed and the mappings. It answers the channels whose guide
// channel is missing from it, and which of those keep the listings they have.
// It records nothing and answers errLineupMoved when a channel is matched to a
// guide channel whose programs were left out, unless this is the read again.
//
// A lineup that moved between its read and the write is matched once more from
// the document at hand: when a scope this match rests on was edited, or when a
// guide source that goes before the others (livetv.GuideScopes.First) lost
// channels to another server's refresh, which would have them until this
// guide's next one.
func (r *Refresher) match(ctx context.Context, source livetv.GuideSource, generation int64, collect *collector, again bool,
	report *Report) (missing []string, kept map[string]bool, err error) {
	before, err := r.Store.listedKeys(ctx, source.ID)
	if err != nil {
		return nil, nil, err
	}
	// A source read from another address is another guide: it says what it
	// says, and nothing the guide before it published is kept.
	replaced := source.PublishedGeneration != generation
	guide := collect.matchChannels(before)
	var (
		mappable []livetv.MappableChannel
		mappings map[string]livetv.GuideMapping
	)
	for rematch := false; ; rematch = true {
		// Matching reads the lineup as it is now, after a read that may have
		// taken minutes, and saves only where nothing changed since
		// (SetMatched).
		if mappable, err = r.Store.mappable(ctx, source.ID); err != nil {
			return nil, nil, err
		}
		first := false
		for i, c := range mappable {
			mappable[i].LastMiss = c.LastMiss || replaced && c.Current.GuideSourceID == source.ID
			first = first || c.Scopes.First(source.ID, c.SourceID)
		}
		mappings = livetv.MatchGuide(source.ID, mappable, guide)
		if !again && slices.ContainsFunc(mappable, func(c livetv.MappableChannel) bool {
			m := mappings[c.ID]
			_, left := collect.leftOut[m.ChannelKey]
			return left && c.Enabled && m.GuideSourceID == source.ID && m.Match.Matched() && !m.Missing
		}) {
			return nil, nil, errLineupMoved
		}
		if !rematch {
			if err := r.Store.ReplaceGuideChannels(ctx, source.ID, generation, collect.listed()); err != nil {
				return nil, nil, err
			}
		}
		if r.matched != nil {
			r.matched()
		}
		lost, err := r.Store.SetMatched(ctx, mappable, mappings)
		if !rematch && (errors.Is(err, livetv.ErrStale) || err == nil && lost > 0 && first) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		break
	}
	report.Mappings = map[livetv.GuideMatch]int{}
	published := map[string]bool{}
	for _, m := range mappings {
		if m.GuideSourceID == source.ID || m.Match == livetv.GuideMatchNone {
			report.Mappings[m.Match]++
		}
		if m.GuideSourceID == source.ID && m.Match.Matched() {
			published[m.ChannelKey] = true
		}
	}
	// What was kept while reading for a guide channel the matching did not
	// map goes before publication, which holds the rest.
	collect.keep(published)
	report.Kept, report.Unmapped, report.OutOfWindow = collect.kept, collect.unmapped, collect.outOfWindow
	if replaced {
		return nil, nil, nil
	}
	kept = map[string]bool{}
	for _, c := range mappable {
		m := mappings[c.ID]
		open, _ := c.OpenTo(source.ID)
		taken := c.TakenFrom == source.ID && open && m.GuideSourceID != source.ID
		if taken || m.Missing && m.GuideSourceID == source.ID {
			missing = append(missing, c.ID)
			// LastMiss is of the guide the channel had: another's first
			// miss is never its last.
			kept[c.ID] = !c.LastMiss || c.Current.GuideSourceID != source.ID
		}
	}
	return missing, kept, nil
}

// gate holds a refresh the shrink gate holds (Store.holdGuide), answering
// its *livetv.HeldError, and logs it when the hold starts and on the first
// refresh of each day it lasts, not on every refresh it holds.
func (r *Refresher) gate(ctx context.Context, guideSourceID string, generation int64, stats livetv.GuideStats, expired, force bool, now time.Time) error {
	held, err := r.Store.holdGuide(ctx, guideSourceID, generation, stats, expired, force, now)
	switch {
	case err != nil:
		return err
	case held != nil:
		if held.Report {
			r.logger().InfoContext(ctx, "a guide refresh was held: its document would blank most of the guide; the published guide is kept",
				"component", "tv", "guide_source_id", guideSourceID, "channels", held.From, "read_channels", held.To,
				"programs", held.FromPrograms, "read_programs", held.ToPrograms, "held_since", held.Since, "reason", held.Code)
		}
		return held
	case force:
		r.logger().InfoContext(ctx, "a forced guide refresh is published past the shrink gate", "component", "tv", "guide_source_id", guideSourceID,
			"channels", stats.Channels, "programs", stats.Programs)
	}
	return nil
}

func (r *Refresher) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

func (r *Refresher) logger() *slog.Logger {
	if r.Logger != nil {
		return r.Logger
	}
	return slog.Default()
}

// collector is the sink a refresh parses into. Matching needs every
// channel of the document, and a document may list a channel anywhere, its
// programs right after it included; so the collector cannot know the
// mappings while it reads. It keeps, instead, every program of a guide
// channel some lineup channel that is turned on could map to by any rule
// (the publication writes no other): one whose key is such a channel's
// guide id (exactly or without case) or an override's
// key, one with a display name that is a lineup channel's name, and one no
// channel element has named yet. That is more than the publication takes,
// never less, unless the lineup changes while it reads (errLineupMoved): a
// unique match is a match, and the publisher writes only what the stored
// mappings ask for, so what is kept beyond costs memory alone.
type collector struct {
	from, to time.Time

	channels []livetv.GuideChannel
	index    map[string]int

	// What a guide channel is matched by, of the lineup channels a refresh
	// of this source may map.
	ids, folded, names, overrides map[string]bool
	// decided keeps each key's answer once its first program was read
	// with its channel known; leftOut keeps the names a key had when one
	// of its programs was left out by that answer.
	decided map[string]bool
	leftOut map[string][]string
	// programmed holds the keys the document gives a program, in the
	// window or not; ahead those it gives one that ends after now.
	programmed, ahead map[string]bool
	now               time.Time
	// coverageEnd includes unmapped and disabled channels.
	coverageEnd time.Time

	// programs are the programs kept, by guide channel key, and order the
	// keys in the order their first program came.
	programs                    map[string][]livetv.GuideProgram
	order                       []string
	kept, unmapped, outOfWindow int
}

func newCollector(source string, mappable []livetv.MappableChannel, now time.Time) *collector {
	c := &collector{now: now, from: now.Add(-livetv.GuidePast), to: now.Add(livetv.GuideFuture), index: map[string]int{}, ids: map[string]bool{}, folded: map[string]bool{},
		names: map[string]bool{}, overrides: map[string]bool{}, decided: map[string]bool{}, leftOut: map[string][]string{},
		programmed: map[string]bool{}, ahead: map[string]bool{},
		programs: map[string][]livetv.GuideProgram{}}
	for _, m := range mappable {
		if !m.Enabled {
			// Matched all the same; nothing of it is published.
			continue
		}
		if current := m.Current; current.Match == livetv.GuideMatchOverride && current.GuideSourceID == source {
			c.overrides[current.ChannelKey] = true
		}
		byID, byName := m.OpenTo(source)
		// Bounded as MatchGuide bounds it, since a guide channel's key is
		// bounded: a long id matches by id, by the digest both became.
		if id := livetv.BoundKey(strings.TrimSpace(m.GuideID)); byID && id != "" {
			c.ids[id], c.folded[strings.ToLower(id)] = true, true
		}
		if name := livetv.NormalizeGuideName(m.Name); byName && name != "" {
			c.names[name] = true
		}
	}
	return c
}

func (c *collector) Channel(channel livetv.GuideChannel) error {
	if i, ok := c.index[channel.Key]; ok {
		// A later element of the id added names. Its next program is
		// decided on all of them, unless one of its programs was left out
		// already: then the key stays as it was decided (matchChannels).
		c.channels[i] = channel
		if _, left := c.leftOut[channel.Key]; !left {
			delete(c.decided, channel.Key)
		}
		return nil
	}
	c.index[channel.Key] = len(c.channels)
	c.channels = append(c.channels, channel)
	return nil
}

// wanted reports whether a program of key may be published.
func (c *collector) wanted(key string) bool {
	if want, ok := c.decided[key]; ok {
		return want
	}
	i, known := c.index[key]
	if !known {
		// Its channel may come later; it is decided then.
		return true
	}
	want := c.overrides[key] || c.ids[key] || c.folded[strings.ToLower(key)] ||
		slices.ContainsFunc(c.channels[i].DisplayNames, func(name string) bool { return c.names[livetv.NormalizeGuideName(name)] })
	c.decided[key] = want
	return want
}

func (c *collector) Program(program livetv.GuideProgram) error {
	// Whether the document gives the channel any program at all, in the
	// window or not: one it gives none is matched by nothing.
	c.programmed[program.ChannelKey] = true
	if !program.EndAt.After(c.from) || !program.StartAt.Before(c.to) {
		c.outOfWindow++
		return nil
	}
	if program.EndAt.After(c.coverageEnd) {
		c.coverageEnd = program.EndAt
	}
	if program.EndAt.After(c.now) {
		c.ahead[program.ChannelKey] = true
	}
	if !c.wanted(program.ChannelKey) {
		if _, left := c.leftOut[program.ChannelKey]; !left {
			if i, known := c.index[program.ChannelKey]; known {
				c.leftOut[program.ChannelKey] = slices.Clone(c.channels[i].DisplayNames)
			}
		}
		c.unmapped++
		return nil
	}
	group, seen := c.programs[program.ChannelKey]
	if !seen {
		c.order = append(c.order, program.ChannelKey)
	}
	c.programs[program.ChannelKey] = append(group, program)
	c.kept++
	return nil
}

// keep drops the programs of every guide channel not in keys, counting them
// as unmapped.
func (c *collector) keep(keys map[string]bool) {
	order := c.order[:0]
	for _, key := range c.order {
		if keys[key] {
			order = append(order, key)
			continue
		}
		n := len(c.programs[key])
		c.kept, c.unmapped = c.kept-n, c.unmapped+n
		delete(c.programs, key)
	}
	c.order = order
}

// drain yields the programs kept, a guide channel at a time, and lets go of
// each channel's as it is taken: the publication that takes them holds them
// once, not twice.
func (c *collector) drain(yield func(livetv.GuideProgram) bool) {
	for i, key := range c.order {
		group := c.programs[key]
		delete(c.programs, key)
		for _, program := range group {
			if !yield(program) {
				c.order = c.order[i+1:]
				return
			}
		}
	}
	c.order = nil
}

// listed is the document's channels that it gives programs: one it gives
// none is matched by nothing new, and is not offered for a mapping or a
// refresh asked for a channel turned on (GuideSourcesFor).
func (c *collector) listed() []livetv.GuideChannel {
	return slices.DeleteFunc(slices.Clone(c.channels), func(g livetv.GuideChannel) bool { return !c.programmed[g.Key] })
}

// matchChannels are the channels matching reads: the document's, except
// that a channel whose programs were left out while reading is matched by
// the names it had then. A name a later element of the same id adds cannot
// bring back the programs already left out, and matching by it would
// publish the rest of the channel alone and delete what it had. before are
// the ids the document applied before this one listed.
func (c *collector) matchChannels(before map[string]bool) []livetv.GuideChannel {
	out := slices.Clone(c.channels)
	for i := range out {
		if names, ok := c.leftOut[out[i].Key]; ok {
			out[i].DisplayNames = names
		}
		out[i].NoPrograms = !c.programmed[out[i].Key]
		out[i].NothingAhead = !c.ahead[out[i].Key]
		out[i].New = !before[out[i].Key]
	}
	return out
}
