package epg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/tv/programkind"
)

// pruneBatch is how many rows one statement of Prune deletes.
const pruneBatch = 10000

// Publisher is livetv.GuidePublisher on PostgreSQL.
//
// Writers hold the channel rows in id order (FOR NO KEY UPDATE). A
// publication also holds its guide source's row first (FOR SHARE). So two
// writers of one channel, on one server or two, take turns, each planning
// from what the other
// committed; a mapping or a source cannot change under a write; and a
// reader, which takes no lock, sees a channel's rows before a write or
// after it, never between, and never two for one time. Time without a
// listing is no row: a read makes a slot of it (tv.Channel).
type Publisher struct {
	pool *pgxpool.Pool
	// Cipher encrypts program images' addresses in their rows. Without it
	// a publication stores no image.
	Cipher *secret.Cipher
	// Now is the publisher's clock; time.Now unless a test sets it.
	Now func() time.Time
	// Changed, when set, is told the channels whose rows a call changed,
	// after they are stored: the wiring passes them to
	// tv.Events.ScheduleChanged, so a viewer's guide reads them again.
	Changed func(ctx context.Context, channelIDs []string)
	// SourcesChanged, when set, is told in Changed's place of a call that
	// changed more than tv.MaxCueIDs channels: the sources of those
	// channels, for tv.Events.SourceSchedulesChanged, one cue and not
	// hundreds.
	SourcesChanged func(ctx context.Context, sourceIDs []string)
}

var _ livetv.GuidePublisher = (*Publisher)(nil)

// NewPublisher writes into pool.
func NewPublisher(pool *pgxpool.Pool) *Publisher {
	return &Publisher{pool: pool, Now: time.Now}
}

func (p *Publisher) now() time.Time { return p.Now().UTC().Truncate(time.Second) }

func (p *Publisher) changed(ctx context.Context, ids []string) {
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) > tv.MaxCueIDs && p.SourcesChanged != nil {
		rows, err := p.pool.Query(ctx, `SELECT DISTINCT source_id FROM tv_channels WHERE id = ANY($1) ORDER BY source_id`, ids)
		if err == nil {
			var sources []string
			if sources, err = pgx.CollectRows(rows, pgx.RowTo[string]); err == nil {
				p.SourcesChanged(ctx, sources)
				return
			}
		}
		// The sources were not read: the channels are told by name.
	}
	if p.Changed != nil && len(ids) > 0 {
		p.Changed(ctx, ids)
	}
}

// row is one stored row of a live channel's timeline.
type row struct {
	ID, ChannelID string
	Start, End    time.Time
	Title         string
	Subtitle      string
	Description   string
	Season        *int
	Episode       *int
	Categories    []string
	Rating        string
	IsLive        bool
	IsNew         bool
	Origin        tv.ProgramOrigin
	SourceID      string
	Generation    int64
	// Kind is what the program was inferred to be (kindsOf).
	Kind programkind.Kind
	// More is what the guide says beyond its titles, nil when it says
	// nothing more: most rows (scheduled slots, bare guides)
	// have none, and a publication holds a million rows at a time. It is
	// shared by the copies of a row a publication makes for each channel,
	// so it is changed only by replacing it (with).
	More *guideFields
}

// unreadableIcon is a stored image address that does not decrypt: no
// address a guide gives (imageAddress) holds a NUL.
const unreadableIcon = "\x00unreadable"

// Program images' addresses are encrypted in their row.
const (
	programTable        = "tv_epg_programs"
	programIconColumn   = "icon_ciphertext"
	programImagesColumn = "images_ciphertext"
)

func (r row) span() span { return span{start: r.Start, end: r.End} }

func programRow(p livetv.GuideProgram, sourceID string, generation int64) row {
	categories := p.Categories
	if categories == nil {
		categories = []string{}
	}
	return row{Start: p.StartAt.UTC(), End: p.EndAt.UTC(), Title: p.Title, Subtitle: p.Subtitle, Description: p.Description,
		Season: p.SeasonNumber, Episode: p.EpisodeNumber, Categories: categories, Rating: p.Rating, IsLive: p.IsLive, IsNew: p.IsNew,
		Origin: tv.ProgramOriginXMLTV, SourceID: sourceID, Generation: generation,
		More: fieldsOf(guideFields{Year: p.Year, IsPremiere: p.IsPremiere, PreviouslyShown: p.PreviouslyShown, StarRating: p.StarRating,
			Language: p.Language, Credits: p.Credits, ExternalIDs: p.ExternalIDs, Icon: p.Icon.Reveal(), Date: p.Date, Images: imagesOf(p.Images)})}
}

// An unchanged image may only use the new guide settings if the new
// document also supplied it. Retained rows keep their old generation.
func renewIcon(stored, r row) bool {
	f := r.fields()
	return stored.Generation != r.Generation && (f.Icon != "" || f.Images != nil)
}

// sameRow compares what the viewer sees, independent of the generation.
func sameRow(stored, r row) bool {
	return stored.End.Equal(r.End) && stored.Title == r.Title && stored.Subtitle == r.Subtitle && stored.Description == r.Description &&
		equalInt(stored.Season, r.Season) && equalInt(stored.Episode, r.Episode) && slices.Equal(stored.Categories, r.Categories) &&
		stored.Rating == r.Rating && stored.IsLive == r.IsLive && stored.IsNew == r.IsNew && stored.Origin == r.Origin &&
		stored.SourceID == r.SourceID && stored.Kind == r.Kind && sameFields(stored.fields(), r.fields())
}

func equalInt(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// mappedChannel is a channel a publication writes, by the guide channel
// it is mapped to.
type mappedChannel struct{ id, key string }

// Publish is livetv.GuidePublisher.Publish. Of the programs it is given it
// keeps only those of a guide channel some lineup channel that is turned on
// is mapped to, so a document of many channels, or a lineup of many
// channels turned off, costs the memory and the writes of the channels
// viewers can see alone.
//
// What it replaces, for each mapped channel: rows are matched by start and
// updated in place, so a program keeps its id; a program the document no
// longer has is deleted if it starts at or after now; one that started
// before now stays as it aired unless a program of the document overlaps
// it, which cuts it or, starting at or before it, replaces it. One past
// retention is replaced, not matched (clearExpired). A channel that was
// mapped to the source and is no longer loses the source's rows from now
// on.
func (p *Publisher) Publish(ctx context.Context, guideSourceID string, generation int64, programs func(yield func(livetv.GuideProgram) bool)) (livetv.PublishResult, error) {
	result, _, err := p.publish(ctx, guideSourceID, generation, programs, func(mappedChannel) bool { return false })
	return result, err
}

// publish is Publish that also answers which channels have listings, and that
// leaves the channels keep names as they are: those that keep their listings
// while their guide channel is missing (recordMisses), and those whose
// programs were left out while the document was read.
func (p *Publisher) publish(ctx context.Context, guideSourceID string, generation int64, programs func(yield func(livetv.GuideProgram) bool),
	keep func(mappedChannel) bool) (livetv.PublishResult, coverage, error) {
	now := p.now()
	covered := coverage{ends: map[string]time.Time{}}
	mapped, err := p.mapped(ctx, guideSourceID)
	if err != nil {
		return livetv.PublishResult{}, covered, err
	}
	if covered.before, err = p.coveredBefore(ctx, guideSourceID, now); err != nil {
		return livetv.PublishResult{}, covered, err
	}
	byKey := make(map[string][]livetv.GuideProgram)
	for _, m := range mapped {
		if !keep(m) {
			byKey[m.key] = nil
		}
	}
	for program := range programs {
		if group, ok := byKey[program.ChannelKey]; ok {
			byKey[program.ChannelKey] = append(group, program)
		}
	}
	from, to := now.Add(-livetv.GuidePast), now.Add(livetv.GuideFuture)
	guide := publication{sourceID: guideSourceID, generation: generation, channels: make(map[string]schedule, len(mapped))}
	schedules := make(map[string]schedule, len(byKey))
	for key, programs := range byKey {
		timeline, capped := normalize(programs, from, to)
		delete(byKey, key)
		rows, kinds := make([]row, len(timeline)), kindsOf(timeline)
		for i, program := range timeline {
			rows[i] = programRow(program, guideSourceID, generation)
			rows[i].Kind = kinds[i]
			if p.Cipher == nil && rows[i].More != nil {
				// No image is stored without the cipher: nor compared.
				rows[i] = rows[i].with(func(f *guideFields) { f.Icon, f.Images = "", nil })
			}
		}
		schedules[key] = schedule{key: key, rows: rows, capped: capped}
	}
	var (
		result  livetv.PublishResult
		changed []string
	)
	ids, mine := make([]string, 0, len(mapped)), make([]string, len(mapped))
	for i, m := range mapped {
		mine[i] = m.id
		if keep(m) {
			result.Kept++
			covered.kept = append(covered.kept, m.id)
			continue
		}
		schedule := schedules[m.key]
		ids, guide.channels[m.id] = append(ids, m.id), schedule
		if n := len(schedule.rows); n > 0 {
			covered.ends[m.id] = schedule.rows[n-1].End
		}
	}
	result.Lost, result.Gained = covered.counts(now)
	// Bound the number of channels locked and programs staged together.
	// Several channels sharing a schedule each need their own stored rows.
	for pending := ids; len(pending) > 0; {
		n := guide.batchSize(pending)
		written, err := p.writeChunk(ctx, pending[:n], now, &guide)
		if err != nil {
			p.changed(ctx, changed)
			return result, covered, err
		}
		for _, w := range written {
			if w.changed {
				changed = append(changed, w.id)
			}
			schedule := guide.channels[w.id]
			result.Channels++
			result.Programs += len(schedule.rows)
			result.Capped += schedule.capped
		}
		pending = pending[n:]
	}
	stale, err := p.clearUnmapped(ctx, guideSourceID, generation, mine, now)
	p.changed(ctx, append(changed, stale...))
	return result, covered, err
}

// kindsOf infers what each program of a guide channel's schedule is.
func kindsOf(timeline []livetv.GuideProgram) []programkind.Kind {
	programs := make([]programkind.Program, len(timeline))
	for i, p := range timeline {
		programs[i] = programkind.Program{Title: p.Title, Description: p.Description, Start: p.StartAt, Length: p.EndAt.Sub(p.StartAt),
			Numbered: p.SeasonNumber != nil || p.EpisodeNumber != nil, Fresh: p.IsLive || p.IsNew}
	}
	return programkind.Infer(programs)
}

// mapped lists the live channels mapped to a guide source.
func (p *Publisher) mapped(ctx context.Context, guideSourceID string) ([]mappedChannel, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT id, guide_channel_key FROM tv_channels
		WHERE guide_source_id = $1 AND guide_match IN ('override', 'guide_id', 'name') AND `+shownChannels+`
		ORDER BY id`, guideSourceID)
	if err != nil {
		return nil, storeError(err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (mappedChannel, error) {
		var m mappedChannel
		return m, row.Scan(&m.id, &m.key)
	})
	return out, storeError(err)
}

// Only these transactions may commit without waiting for disk. A refresh
// can regenerate any guide rows lost in a crash.
func (p *Publisher) inChannelTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL synchronous_commit TO off`); err != nil {
			return storeError(err)
		}
		return fn(tx)
	})
}

// openIcons decrypts stored rows' image addresses, so a publication
// compares them with the guide's. One that does not decrypt (sealed under a
// key the server no longer has) reads as unreadableIcon, which no guide's
// address equals: the row is written again, with the guide's image sealed
// under the current key, or with none.
func (p *Publisher) openIcons(stored []row) {
	for i := range stored {
		more := stored[i].More
		if more == nil {
			continue
		}
		if p.Cipher == nil {
			// Nothing to compare with: the guide's rows hold no image either.
			more.Images = nil
			continue
		}
		// Read from the database, so the fields are the row's own: changed
		// in place.
		if more.IconCiphertext != "" {
			plain, err := p.Cipher.Decrypt(more.IconCiphertext, secret.RowAAD(programTable, programIconColumn, stored[i].ID))
			if err != nil {
				plain = unreadableIcon
			}
			more.Icon = plain
		}
		if images := more.Images; images != nil {
			plain, err := p.Cipher.Decrypt(images.ciphertext, secret.RowAAD(programTable, programImagesColumn, stored[i].ID))
			if err != nil || json.Unmarshal([]byte(plain), images) != nil ||
				images.Owner != "" && images.Owner != stored[i].imagesOwner() {
				*images = guideImages{Still: unreadableIcon, ciphertext: images.ciphertext}
			}
		}
	}
}

// sealIcons encrypts the image addresses of each row a plan writes from the
// guide, under the row's id, which an insert is given here. A cut of a
// stored row keeps its ciphertexts.
func (p *Publisher) sealIcons(pl *plan) error {
	// one is what the row stores for an address: none without the cipher,
	// and its own ciphertext for a stored row's.
	one := func(plain, stored, column, id string) (string, error) {
		switch {
		case plain == "" || p.Cipher == nil:
			return "", nil
		case stored != "":
			return stored, nil
		}
		sealed, err := p.Cipher.Encrypt(plain, secret.RowAAD(programTable, column, id))
		if err != nil {
			return "", fmt.Errorf("epg: seal a program image's address: %w", err)
		}
		return sealed, nil
	}
	seal := func(r *row) error {
		if r.Origin != tv.ProgramOriginXMLTV || r.SourceID == "" || r.More == nil {
			return nil
		}
		f := r.fields()
		if f.Icon == "" && f.IconCiphertext == "" && f.Images == nil {
			return nil
		}
		icon, err := one(f.Icon, f.IconCiphertext, programIconColumn, r.ID)
		if err != nil {
			return err
		}
		images := f.Images
		if images != nil {
			sealed := *images
			sealed.Owner = r.imagesOwner()
			if sealed.ciphertext, err = one(sealed.encode(), images.ciphertext, programImagesColumn, r.ID); err != nil {
				return err
			}
			images = &sealed
		}
		// The fields may be shared with this row's copies for other
		// channels, whose ids seal them differently.
		*r = r.with(func(f *guideFields) { f.IconCiphertext, f.Images = icon, images })
		return nil
	}
	for i := range pl.inserts {
		pl.inserts[i].ID = uuid.NewString()
		if err := seal(&pl.inserts[i]); err != nil {
			return err
		}
	}
	for _, rows := range [][]row{pl.updates, pl.moved} {
		for i := range rows {
			if err := seal(&rows[i]); err != nil {
				return err
			}
		}
	}
	return nil
}

// clearUnmapped removes, from now on, a source's rows from the channels
// that carry some and are no longer mapped to it, and answers them.
func (p *Publisher) clearUnmapped(ctx context.Context, sourceID string, generation int64, keep []string, now time.Time) (cleared []string, err error) {
	channels, err := p.unmappedWithRows(ctx, sourceID, keep, now)
	if err != nil {
		return nil, err
	}
	for _, channelID := range channels {
		err := p.inChannelTx(ctx, func(tx pgx.Tx) error {
			if err := lockGeneration(ctx, tx, sourceID, generation); err != nil {
				return err
			}
			var source, match string
			err := tx.QueryRow(ctx, `SELECT COALESCE(guide_source_id, ''), guide_match FROM tv_channels WHERE id = $1 FOR NO KEY UPDATE`,
				channelID).Scan(&source, &match)
			if err != nil {
				return storeError(err)
			}
			matched := livetv.GuideMatch(match).Matched()
			if source == sourceID && matched {
				// Mapped again meanwhile: its next publication is the
				// source's.
				return nil
			}
			if !matched {
				// Unmatched, shared_id included (which still names the
				// source): no source's rows are its own.
				source = ""
			}
			n, err := clearGuideRows(ctx, tx, channelID, source, now)
			if err != nil {
				return err
			}
			if livetv.GuideMatch(match) == livetv.GuideMatchSharedID {
				// The guide channel was never this channel's: the program on
				// air ends now, not when the guide says.
				tag, err := tx.Exec(ctx, `
					UPDATE tv_epg_programs SET end_at = $3
					WHERE channel_id = $1 AND origin = 'xmltv' AND epg_source_id = $2 AND start_at < $3 AND end_at > $3`,
					channelID, sourceID, now)
				if err != nil {
					return storeError(err)
				}
				n += int(tag.RowsAffected())
			}
			if n > 0 {
				cleared = append(cleared, channelID)
			}
			return nil
		})
		if err != nil && !errors.Is(err, livetv.ErrNotFound) {
			return cleared, err
		}
	}
	return cleared, nil
}

// unmappedWithRows lists the channels that carry rows of the source ending
// after now, other than keep, and are no longer mapped to it. A channel
// still mapped to it, which a publication passes over only because it is
// turned off, is left out here: thousands of them would otherwise each
// cost a transaction at every refresh until their rows aged out.
func (p *Publisher) unmappedWithRows(ctx context.Context, sourceID string, keep []string, now time.Time) ([]string, error) {
	if keep == nil {
		// An empty array, not NULL, which would keep every channel.
		keep = []string{}
	}
	rows, err := p.pool.Query(ctx, `
		SELECT DISTINCT p.channel_id FROM tv_epg_programs p JOIN tv_channels c ON c.id = p.channel_id
		WHERE p.epg_source_id = $1 AND p.end_at > $2 AND NOT (p.channel_id = ANY($3))
		  AND (c.guide_source_id IS DISTINCT FROM $1 OR c.guide_match NOT IN ('override', 'guide_id', 'name'))
		ORDER BY p.channel_id`, sourceID, now, keep)
	if err != nil {
		return nil, storeError(err)
	}
	channels, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return channels, storeError(err)
}

// clearGuideRows deletes a channel's guide rows that start at or after now
// and were published by a source other than keep. Rows that started stay
// as they aired.
func clearGuideRows(ctx context.Context, tx pgx.Tx, channelID, keep string, now time.Time) (int, error) {
	tag, err := tx.Exec(ctx, `
		DELETE FROM tv_epg_programs
		WHERE channel_id = $1 AND origin = 'xmltv' AND start_at >= $2 AND epg_source_id IS DISTINCT FROM NULLIF($3, '')`,
		channelID, now, keep)
	if err != nil {
		return 0, storeError(err)
	}
	return int(tag.RowsAffected()), nil
}

const rowColumns = `id, start_at, end_at, title, subtitle, description, season_number, episode_number, categories, rating,
	is_live, is_new, origin, COALESCE(epg_source_id, ''), COALESCE(epg_generation, 0), COALESCE(release_year, 0), is_premiere,
	previously_shown, star_rating, language, NULLIF(credits, '[]'::jsonb), NULLIF(external_ids, '{}'::jsonb), icon_ciphertext,
	inferred_kind, images_ciphertext, COALESCE(to_char(release_date, 'YYYY-MM-DD'), '')`

// readTimelines visits each locked channel in the database's id order,
// including channels with no rows. Reuse the buffer across channels so a
// batch of long schedules needs room for only the largest one at a time.
func readTimelines(ctx context.Context, tx pgx.Tx, ids []string, from time.Time, visit func(int, []row) error) error {
	if len(ids) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT channel_id, `+rowColumns+` FROM tv_epg_programs
		WHERE channel_id = ANY($1) AND end_at > $2 ORDER BY channel_id, start_at`, ids, from)
	if err != nil {
		return storeError(err)
	}
	defer rows.Close()
	var stored []row
	index := 0
	finish := func() error {
		err := visit(index, stored)
		stored = stored[:0]
		index++
		return err
	}
	for rows.Next() {
		var (
			x               row
			f               guideFields
			origin          string
			credits, extIDs []byte
			images          string
		)
		err := rows.Scan(&x.ChannelID, &x.ID, &x.Start, &x.End, &x.Title, &x.Subtitle, &x.Description, &x.Season, &x.Episode, &x.Categories,
			&x.Rating, &x.IsLive, &x.IsNew, &origin, &x.SourceID, &x.Generation, &f.Year, &f.IsPremiere, &f.PreviouslyShown,
			&f.StarRating, &f.Language, &credits, &extIDs, &f.IconCiphertext, &x.Kind, &images, &f.Date)
		if err != nil {
			return storeError(err)
		}
		for index < len(ids) && ids[index] != x.ChannelID {
			if err := finish(); err != nil {
				return err
			}
		}
		if index == len(ids) {
			return errors.New("epg: timeline outside the locked channel order")
		}
		x.Origin, x.Start, x.End = tv.ProgramOrigin(origin), x.Start.UTC(), x.End.UTC()
		f.Credits, f.ExternalIDs = decodeCredits(credits), decodeExternalIDs(extIDs)
		if images != "" {
			f.Images = &guideImages{ciphertext: images}
		}
		x.More = fieldsOf(f)
		stored = append(stored, x)
	}
	if err := rows.Err(); err != nil {
		return storeError(err)
	}
	for index < len(ids) {
		if err := finish(); err != nil {
			return err
		}
	}
	return nil
}

// plan is the writes that make a channel's stored rows a timeline.
type plan struct {
	deletes    []string
	renewIcons []string
	// moved are rows whose images alone changed address (keepSaved): written,
	// and no change to a viewer.
	moved []row
	// updates keep their row's id; inserts get a new one.
	updates, inserts []row
}

func (p plan) changesSchedule() bool { return len(p.deletes)+len(p.updates)+len(p.inserts) != 0 }

// planPublication plans one channel's publication of rows over stored (see
// Publish for the rule).
func planPublication(stored, rows []row, now time.Time) plan {
	if len(stored) == 0 {
		return plan{inserts: slices.Clone(rows)}
	}
	if samePrograms(stored, rows) {
		return plan{}
	}
	var out plan
	byStart := make(map[int64]int, len(stored))
	for i, s := range stored {
		if s.Origin != tv.ProgramOriginPlaceholder {
			// The row of an older server's slot is never a program's: the
			// clean-up may be deleting it (Prune).
			byStart[s.Start.Unix()] = i
		}
	}
	matched := make([]bool, len(stored))
	for _, r := range rows {
		i, ok := byStart[r.Start.Unix()]
		if !ok {
			out.inserts = append(out.inserts, r)
			continue
		}
		matched[i] = true
		if !sameRow(stored[i], r) {
			r.ID = stored[i].ID
			r, same := keepSaved(stored[i], r, now)
			if same {
				out.moved = append(out.moved, r)
			} else {
				out.updates = append(out.updates, r)
			}
		} else if renewIcon(stored[i], r) {
			out.renewIcons = append(out.renewIcons, stored[i].ID)
		}
	}
	for i, s := range stored {
		if matched[i] || s.Origin == tv.ProgramOriginScheduled {
			continue
		}
		first, overlapped := firstOverlap(rows, s.span())
		switch {
		case s.Origin == tv.ProgramOriginPlaceholder:
			// Stored by an older server; nothing reads it.
			out.deletes = append(out.deletes, s.ID)
		case overlapped && s.Start.Before(now) && s.Start.Before(first.start):
			cut := s
			cut.End = first.start
			out.updates = append(out.updates, cut)
		case overlapped:
			out.deletes = append(out.deletes, s.ID)
		case s.Origin == tv.ProgramOriginXMLTV && !s.Start.Before(now):
			out.deletes = append(out.deletes, s.ID)
		}
	}
	return out
}

// samePrograms skips the edit plan when the schedule already matches.
func samePrograms(stored, rows []row) bool {
	for _, s := range stored {
		if len(rows) == 0 || !s.Start.Equal(rows[0].Start) || !sameRow(s, rows[0]) || renewIcon(s, rows[0]) {
			return false
		}
		rows = rows[1:]
	}
	return len(rows) == 0
}

// firstOverlap finds the earliest of rows, which are sorted and do not
// overlap, that overlaps s.
func firstOverlap(rows []row, s span) (span, bool) {
	i, _ := slices.BinarySearchFunc(rows, s.start, func(r row, t time.Time) int {
		if !r.End.After(t) {
			return -1
		}
		return 1
	})
	if i < len(rows) && rows[i].span().overlaps(s) {
		return rows[i].span(), true
	}
	return span{}, false
}

// apply writes the plan: deletes, then updates, then inserts, so no
// statement meets a start another one is about to give up.
func (p plan) apply(ctx context.Context, tx pgx.Tx, generation int64) error {
	if len(p.renewIcons) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE tv_epg_programs SET epg_generation = $1 WHERE id = ANY($2)`, generation, p.renewIcons); err != nil {
			return storeError(err)
		}
	}
	for batch := range slices.Chunk(p.moved, 1000) {
		if err := moveImages(ctx, tx, batch); err != nil {
			return err
		}
	}
	for batch := range slices.Chunk(p.deletes, 1000) {
		if _, err := tx.Exec(ctx, `DELETE FROM tv_epg_programs WHERE id = ANY($1)`, batch); err != nil {
			return storeError(err)
		}
	}
	for batch := range slices.Chunk(p.updates, 1000) {
		if err := writeRows(ctx, tx, batch, true); err != nil {
			return err
		}
	}
	for batch := range slices.Chunk(p.inserts, 1000) {
		if err := writeRows(ctx, tx, batch, false); err != nil {
			return err
		}
	}
	return nil
}

// moveImages writes the image addresses of rows, and that their guide gave
// them in this generation.
func moveImages(ctx context.Context, tx pgx.Tx, rows []row) error {
	ids, icons, images, generations := make([]string, len(rows)), make([]string, len(rows)), make([]string, len(rows)), make([]int64, len(rows))
	for i, r := range rows {
		f := r.fields()
		ids[i], icons[i], generations[i] = r.ID, f.IconCiphertext, r.Generation
		if f.Images != nil {
			images[i] = f.Images.ciphertext
		}
	}
	_, err := tx.Exec(ctx, `
		UPDATE tv_epg_programs p SET icon_ciphertext = t.icon, images_ciphertext = t.images, epg_generation = t.generation
		FROM unnest($1::text[], $2::text[], $3::text[], $4::bigint[]) AS t (id, icon, images, generation)
		WHERE p.id = t.id`, ids, icons, images, generations)
	return storeError(err)
}

// writeRows updates rows by id, or inserts them with new ids, in one
// statement.
func writeRows(ctx context.Context, tx pgx.Tx, rows []row, update bool) error {
	n := len(rows)
	var (
		ids, titles, subtitles, descriptions, ratings, categories, origins, sources = make([]string, n), make([]string, n),
			make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n)
		starts, ends      = make([]time.Time, n), make([]time.Time, n)
		seasons, episodes = make([]*int, n), make([]*int, n)
		lives, news       = make([]bool, n), make([]bool, n)
		generations       = make([]*int64, n)
		channels          = make([]string, n)
	)
	var (
		years              []*int
		premieres, repeats = make([]bool, n), make([]bool, n)
		stars, languages   = make([]string, n), make([]string, n)
		creditss, extIDss  = make([]string, n), make([]string, n)
		icons, kinds       = make([]string, n), make([]string, n)
		images, dates      = make([]string, n), make([]string, n)
		wides, posters     = make([]bool, n), make([]bool, n)
	)
	years = make([]*int, n)
	for i, r := range rows {
		ids[i], channels[i], kinds[i] = r.ID, r.ChannelID, string(r.Kind)
		if !update && ids[i] == "" {
			ids[i] = uuid.NewString()
		}
		if f := r.More; f != nil {
			if f.Year != 0 {
				years[i] = &f.Year
			}
			premieres[i], repeats[i], stars[i], languages[i], icons[i] = f.IsPremiere, f.PreviouslyShown, f.StarRating, f.Language, f.IconCiphertext
			dates[i] = f.Date
			if f.Images != nil && f.Images.ciphertext != "" {
				images[i] = f.Images.ciphertext
				wides[i], posters[i] = f.Images.Still != "" || f.Images.Backdrop != "", f.Images.Poster != ""
			}
			creditss[i], extIDss[i] = encodeCredits(f.Credits), encodeExternalIDs(f.ExternalIDs)
		}
		starts[i], ends[i], titles[i], subtitles[i], descriptions[i] = r.Start, r.End, r.Title, r.Subtitle, r.Description
		seasons[i], episodes[i], ratings[i], lives[i], news[i], origins[i], sources[i] = r.Season, r.Episode, r.Rating, r.IsLive, r.IsNew, string(r.Origin), r.SourceID
		encoded, _ := json.Marshal(r.Categories) // a []string always encodes
		categories[i] = string(encoded)
		if r.SourceID != "" {
			generations[i] = &r.Generation
		}
	}
	values := `unnest($1::text[], $2::timestamptz[], $3::timestamptz[], $4::text[], $5::text[], $6::text[], $7::int[], $8::int[],
		$9::text[], $10::text[], $11::bool[], $12::bool[], $13::text[], $14::text[], $15::bigint[], $16::text[], $17::int[], $18::bool[],
		$19::bool[], $20::text[], $21::text[], $22::text[], $23::text[], $24::text[], $25::text[],
		$26::text[], $27::bool[], $28::bool[], $29::text[])
		AS t (id, start_at, end_at, title, subtitle, description, season_number, episode_number, categories, rating, is_live, is_new,
			origin, epg_source_id, epg_generation, channel_id, release_year, is_premiere, previously_shown, star_rating, language, credits,
			external_ids, icon_ciphertext, inferred_kind, images_ciphertext, has_wide_image, has_poster, release_date)`
	args := []any{ids, starts, ends, titles, subtitles, descriptions, seasons, episodes, categories, ratings, lives, news, origins, sources, generations, channels,
		years, premieres, repeats, stars, languages, creditss, extIDss, icons, kinds, images, wides, posters, dates}
	var sql string
	if update {
		sql = `UPDATE tv_epg_programs p SET start_at = t.start_at, end_at = t.end_at, title = t.title, subtitle = t.subtitle,
				description = t.description, season_number = t.season_number, episode_number = t.episode_number,
				categories = ARRAY(SELECT jsonb_array_elements_text(t.categories::jsonb)), rating = t.rating, is_live = t.is_live,
				is_new = t.is_new, origin = t.origin, epg_source_id = NULLIF(t.epg_source_id, ''), epg_generation = t.epg_generation,
				release_year = t.release_year, is_premiere = t.is_premiere, previously_shown = t.previously_shown,
				star_rating = t.star_rating, language = t.language, credits = COALESCE(NULLIF(t.credits, '')::jsonb, '[]'::jsonb),
				external_ids = COALESCE(NULLIF(t.external_ids, '')::jsonb, '{}'::jsonb),
				icon_ciphertext = t.icon_ciphertext, inferred_kind = t.inferred_kind,
				images_ciphertext = t.images_ciphertext, has_wide_image = t.has_wide_image, has_poster = t.has_poster,
				release_date = NULLIF(t.release_date, '')::date
			FROM ` + values + ` WHERE p.id = t.id AND p.channel_id = t.channel_id`
	} else {
		sql = `INSERT INTO tv_epg_programs (id, channel_id, start_at, end_at, title, subtitle, description, season_number, episode_number,
				categories, rating, is_live, is_new, origin, epg_source_id, epg_generation, release_year, is_premiere, previously_shown,
				star_rating, language, credits, external_ids, icon_ciphertext, inferred_kind, images_ciphertext, has_wide_image,
				has_poster, release_date)
			SELECT t.id, t.channel_id, t.start_at, t.end_at, t.title, t.subtitle, t.description, t.season_number, t.episode_number,
				ARRAY(SELECT jsonb_array_elements_text(t.categories::jsonb)), t.rating, t.is_live, t.is_new, t.origin,
				NULLIF(t.epg_source_id, ''), t.epg_generation, t.release_year, t.is_premiere, t.previously_shown, t.star_rating,
				t.language, COALESCE(NULLIF(t.credits, '')::jsonb, '[]'::jsonb),
				COALESCE(NULLIF(t.external_ids, '')::jsonb, '{}'::jsonb), t.icon_ciphertext, t.inferred_kind,
				t.images_ciphertext, t.has_wide_image, t.has_poster, NULLIF(t.release_date, '')::date
			FROM ` + values
	}
	if _, err := tx.Exec(ctx, sql, args...); err != nil {
		return fmt.Errorf("epg: write programs: %w", storeError(err))
	}
	return nil
}

// Prune is livetv.GuidePublisher.Prune: live channels' rows that ended
// before now-GuidePast, in batches so no statement holds many rows; and the
// rows an older server stored for time without a listing, which nothing
// reads any more.
func (p *Publisher) Prune(ctx context.Context, now time.Time) (int, error) {
	before := now.Add(-livetv.GuidePast)
	total, err := p.deleteBatches(ctx, `end_at < $1 AND origin IN ('xmltv', 'placeholder')`, before)
	if err != nil {
		return total, err
	}
	// Such rows covered every hour of two days ahead, so one that is left
	// shows among those that end within the day. The sweep goes by the hour
	// a row ends in, which the retention index finds.
	var stored bool
	if err := p.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM tv_epg_programs WHERE end_at >= $1 AND end_at < $2 AND origin = 'placeholder')`,
		now, now.Add(24*time.Hour)).Scan(&stored); err != nil || !stored {
		return total, storeError(err)
	}
	for hour := before; hour.Before(now.Add(storedPlaceholdersReach)); hour = hour.Add(time.Hour) {
		n, err := p.deleteBatches(ctx, `end_at >= $1 AND end_at < $1 + interval '1 hour' AND origin = 'placeholder'`, hour)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// storedPlaceholdersReach is how far ahead an older server's rows end: two
// days, and a slot of up to a day over them.
const storedPlaceholdersReach = 73 * time.Hour

// deleteBatches deletes the rows where selects, pruneBatch a statement. It
// passes over a row a publication holds, which would else wait for one of
// this batch's: the next run finds it. The condition is asked again of the
// row as it is when it is deleted.
func (p *Publisher) deleteBatches(ctx context.Context, where string, at time.Time) (int, error) {
	total := 0
	for {
		tag, err := p.pool.Exec(ctx, `DELETE FROM tv_epg_programs WHERE id IN (
			SELECT id FROM tv_epg_programs WHERE `+where+` LIMIT $2 FOR UPDATE SKIP LOCKED) AND `+where, at, pruneBatch)
		if err != nil {
			return total, storeError(err)
		}
		total += int(tag.RowsAffected())
		if tag.RowsAffected() < pruneBatch {
			return total, nil
		}
	}
}
