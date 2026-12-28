package dialogue

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/mediatrack"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

// The kinds of source, in the order they rank.
const (
	KindEmbedded   = "embedded"
	KindSidecar    = "sidecar"
	KindDownloaded = "downloaded"
	// KindPicture is an embedded PGS track, whose text is read from its
	// pictures.
	KindPicture = "picture"
)

// SourceReads is what listing a file's sources reads besides the file record.
// *subtitles.PgRepository implements it.
type SourceReads interface {
	ListDownloadedSubtitlesForFiles(ctx context.Context, fileIDs []int) (map[int][]subtitles.DownloadedSubtitle, error)
	ExternalTimingsByContent(ctx context.Context, keys []subtitles.ExternalTimingKey) (map[subtitles.ExternalTimingKey]*subtitles.ExternalTiming, error)
}

// Candidate is one source a transcript could be read from: its descriptor and
// the record it describes (exactly one of Track, Sidecar and Download is set,
// by Ref.Kind; a picture source sets Track).
type Candidate struct {
	Ref      SourceRef
	Track    *models.SubtitleTrack
	Sidecar  *models.ExternalSubtitle
	Download *subtitles.DownloadedSubtitle
}

const (
	// discoveryDeadline is how long Current waits for the stats of one
	// call; CurrentByLanguage takes its caller's. A stat on a stalled
	// network mount can block until the mount answers, so the call must not
	// wait for it: a file still unanswered at the deadline is reported as
	// such, and the files on healthy mounts are answered.
	discoveryDeadline = 5 * time.Second
	// discoveryWorkers is how many files Current and CurrentByLanguage list at
	// once. A file's own stats stay one after another.
	discoveryWorkers = 64
)

// Lister lists the sources of files. It reads the file records it is given,
// one stat per sidecar it reaches, and SourceReads.
type Lister struct {
	Reads SourceReads
	// Stat describes a sidecar; fspath.StatContext when nil.
	Stat func(ctx context.Context, path string) (os.FileInfo, error)
	// Pictures says which languages this server reads from picture tracks;
	// nil when it reads none.
	Pictures PictureLanguages
	// Rows tells Languages which picture tracks could not be read; set with
	// Pictures.
	Rows ReadStore
	// deadline replaces discoveryDeadline when set; tests shorten it.
	deadline time.Duration
}

// PictureLanguages reports whether picture subtitles in language, a
// LanguageKey, can be read. *pgstext.Reader implements it.
type PictureLanguages interface {
	Reads(language string) bool
}

// IdentityOf is the identity of file as a transcript records it.
func IdentityOf(file *models.MediaFile) Identity {
	return Identity{FileHash: file.FileHash, FileSize: file.FileSize, DurationSeconds: file.Duration}
}

// Describe is the one function that decides which source a transcript is read
// from and what it records, for the builder and for readers. It walks
// candidates in rank order: a candidate equal to an entry of skipped (a source
// that failed and has not changed since) goes into the result's Skipped, and
// the first other one is Chosen. Chosen is nil when none is left.
func Describe(candidates, skipped []SourceRef) Source {
	var src Source
	for _, c := range candidates {
		if slices.Contains(skipped, c) {
			src.Skipped = append(src.Skipped, c)
			continue
		}
		chosen := c
		src.Chosen = &chosen
		break
	}
	return src
}

// Equal reports whether s and o describe the same sources.
func (s Source) Equal(o Source) bool {
	if (s.Chosen == nil) != (o.Chosen == nil) || (s.Chosen != nil && *s.Chosen != *o.Chosen) {
		return false
	}
	return slices.Equal(s.Skipped, o.Skipped)
}

// withContent is the sidecar ref that records the bytes a build read: their
// hash and the correction stored for them (row may be nil).
func withContent(ref SourceRef, sha256 string, row *subtitles.ExternalTiming) SourceRef {
	ref.ContentHash = sha256
	ref.TimingID, ref.TimingRev = 0, 0
	if row != nil {
		ref.TimingID, ref.TimingRev = row.ID, row.Revision
	}
	return ref
}

func refsOf(cs []Candidate) []SourceRef {
	refs := make([]SourceRef, len(cs))
	for i, c := range cs {
		refs[i] = c.Ref
	}
	return refs
}

// Candidates lists each file's sources in language, in rank order: embedded
// text tracks, then text sidecars, then downloaded subtitles, then embedded
// picture tracks when the server reads them in language; within a kind a
// regular track before a hearing-impaired one, except that a downloaded
// subtitle Silo's AI made ranks after every other download. A source that is
// forced, a commentary, or has no language tag that matches language
// (LanguageKey on both sides) is not a candidate. stored holds each
// file's current row descriptor, which lends a sidecar its content hash while
// its size and modification time are unchanged.
func (l *Lister) Candidates(ctx context.Context, files []*models.MediaFile, language string, stored map[int]Source) (map[int][]Candidate, error) {
	return l.list(ctx, files, language, stored, false)
}

// Current describes each file's sources in language as they are now, for
// comparing with the descriptor its row stores. It is CurrentByLanguage with
// one language for every file and discoveryDeadline, or the Lister's own
// deadline when a test set one.
func (l *Lister) Current(ctx context.Context, files []*models.MediaFile, language string, stored map[int]Source) (current map[int]Source, unanswered map[int]bool, err error) {
	languages := make(map[int]string, len(files))
	for _, f := range files {
		languages[f.ID] = language
	}
	deadline := l.deadline
	if deadline == 0 {
		deadline = discoveryDeadline
	}
	return l.CurrentByLanguage(ctx, files, languages, stored, deadline)
}

// CurrentByLanguage describes each file's sources as they are now, each in its
// own language (languages is keyed by file ID; a file with no entry has no
// source), for comparing with the descriptor its row stores. It stops at the
// first source not in the row's Skipped, so it stats no sidecar below the one a
// build would read.
//
// The files are listed at once (discoveryWorkers at a time) and the stats of
// the whole call, whatever languages the files are in, end at deadline. A file
// whose stat had not answered by then has no entry in the first result and is
// true in the second: its sources cannot be known now, and a later call asks
// again. The files that have no sidecar to stat are never among them. Only the
// end of ctx itself, or a failed read, is an error.
func (l *Lister) CurrentByLanguage(ctx context.Context, files []*models.MediaFile, languages map[int]string, stored map[int]Source, deadline time.Duration) (current map[int]Source, unanswered map[int]bool, err error) {
	in, err := l.fetch(ctx, files, stored)
	if err != nil {
		return nil, nil, err
	}
	discovery, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	lists := make([][]Candidate, len(files))
	errs := make([]error, len(files))
	var group errgroup.Group
	group.SetLimit(discoveryWorkers)
	for i, f := range files {
		group.Go(func() error {
			lists[i], errs[i] = l.listFile(discovery, in, f, languages[f.ID], stored[f.ID], true)
			return nil
		})
	}
	_ = group.Wait()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	current = make(map[int]Source, len(files))
	for i, f := range files {
		if errs[i] != nil {
			// Only the discovery deadline ends a listing while ctx lives.
			if unanswered == nil {
				unanswered = map[int]bool{}
			}
			unanswered[f.ID] = true
			continue
		}
		current[f.ID] = Describe(refsOf(lists[i]), stored[f.ID].Skipped)
	}
	return current, unanswered, nil
}

// fileReads is what listing needs for a set of files besides the file records.
type fileReads struct {
	downloads map[int][]subtitles.DownloadedSubtitle
	timings   map[subtitles.ExternalTimingKey]*subtitles.ExternalTiming
	stat      func(ctx context.Context, path string) (os.FileInfo, error)
}

// fetch reads the downloaded subtitles of files and the timing rows of the
// sidecars their stored descriptors know.
func (l *Lister) fetch(ctx context.Context, files []*models.MediaFile, stored map[int]Source) (fileReads, error) {
	ids := make([]int, len(files))
	for i, f := range files {
		ids[i] = f.ID
	}
	downloads, err := l.Reads.ListDownloadedSubtitlesForFiles(ctx, ids)
	if err != nil {
		return fileReads{}, fmt.Errorf("list downloaded subtitles: %w", err)
	}
	var keys []subtitles.ExternalTimingKey
	for _, f := range files {
		for _, ref := range knownRefs(stored[f.ID]) {
			if ref.Kind == KindSidecar && ref.ContentHash != "" {
				keys = append(keys, subtitles.ExternalTimingKey{MediaFileID: f.ID, ContentSHA256: ref.ContentHash})
			}
		}
	}
	var timings map[subtitles.ExternalTimingKey]*subtitles.ExternalTiming
	if len(keys) > 0 {
		if timings, err = l.Reads.ExternalTimingsByContent(ctx, keys); err != nil {
			return fileReads{}, fmt.Errorf("read sidecar subtitle timings: %w", err)
		}
	}
	stat := l.Stat
	if stat == nil {
		stat = fspath.StatContext
	}
	return fileReads{downloads: downloads, timings: timings, stat: stat}, nil
}

func (l *Lister) list(ctx context.Context, files []*models.MediaFile, language string, stored map[int]Source, untilFirstUnskipped bool) (map[int][]Candidate, error) {
	in, err := l.fetch(ctx, files, stored)
	if err != nil {
		return nil, err
	}
	out := make(map[int][]Candidate, len(files))
	for _, f := range files {
		if out[f.ID], err = l.listFile(ctx, in, f, language, stored[f.ID], untilFirstUnskipped); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// listFile lists one file's sources in rank order, stopping where add says to
// when untilFirstUnskipped. The only error is the end of ctx.
func (l *Lister) listFile(ctx context.Context, in fileReads, f *models.MediaFile, language string, row Source, untilFirstUnskipped bool) ([]Candidate, error) {
	var list []Candidate
	// add appends c and reports whether the walk goes on: a walk that stops
	// at the first source not skipped ends at the one a build would read.
	add := func(c Candidate) bool {
		list = append(list, c)
		return !untilFirstUnskipped || slices.Contains(row.Skipped, c.Ref)
	}
	more := true
	for _, c := range trackCandidates(f, language, KindEmbedded, usableTrack) {
		if more = add(c); !more {
			break
		}
	}
	if more {
		var statErr error
		if more, statErr = sidecarCandidates(ctx, in.stat, f, language, row, in.timings, add); statErr != nil {
			return nil, statErr
		}
	}
	if more {
		for _, c := range downloadedCandidates(in.downloads[f.ID], language) {
			if more = add(c); !more {
				break
			}
		}
	}
	if more {
		for _, c := range l.pictureCandidates(f, language, row) {
			if !add(c) {
				break
			}
		}
	}
	return list, nil
}

// knownRefs returns every source a descriptor names: the ones skipped, then
// the one chosen.
func knownRefs(src Source) []SourceRef {
	refs := slices.Clone(src.Skipped)
	if src.Chosen != nil {
		refs = append(refs, *src.Chosen)
	}
	return refs
}

// sameLanguage reports whether tag and language have the same LanguageKey:
// the same language and script, whatever the region. An untagged source never
// matches.
func sameLanguage(tag, language string) bool {
	key, err := LanguageKey(tag)
	if err != nil {
		return false
	}
	wanted, err := LanguageKey(language)
	return err == nil && key == wanted
}

// textCodec reports whether codec is a text subtitle the index reads and
// FFmpeg converts to SubRip or ASS.
func textCodec(codec string) bool {
	switch playback.SubtitleCodecFamilyV3(codec) {
	case "subrip", "ass", "webvtt", "mov_text":
		return true
	}
	return false
}

// textFormat reports whether format is a text sidecar format.
func textFormat(format string) bool {
	switch subtitles.SubtitleFormat(strings.ToLower(strings.TrimSpace(format))) {
	case subtitles.FormatSRT, subtitles.FormatVTT, subtitles.FormatASS, subtitles.FormatSSA:
		return true
	}
	return false
}

// usableTrack, usableSidecar and usableDownload are the filters every source
// passes, apart from its language: a text track or file that is not forced
// and not a commentary. Candidates and Languages share them, so a language is
// offered only when a build could read a source in it.
func usableTrack(t *models.SubtitleTrack) bool {
	return textCodec(t.Codec) && !t.Forced && !mediatrack.IsCommentarySubtitle(*t)
}

// usablePicture is usableTrack for a PGS track, which is found by its
// container track ID.
func usablePicture(t *models.SubtitleTrack) bool {
	return playback.IsPGS(t.Codec) && t.ContainerTrackID != "" &&
		!t.Forced && !mediatrack.IsCommentarySubtitle(*t)
}

func usableSidecar(s *models.ExternalSubtitle) bool {
	return textFormat(s.Format) && !s.Forced && !mediatrack.IsCommentaryExternal(*s)
}

func usableDownload(d *subtitles.DownloadedSubtitle) bool { return textFormat(string(d.Format)) }

// Languages returns the LanguageKey of each file's sources, sorted and
// without repeats, without touching the file system: a sidecar counts while
// its record lists it. A language only picture tracks offer is left out while
// their last read counts as failed, so a reader falls back to a language with
// text instead of waiting out the backoff. A file with no usable source is
// absent.
func (l *Lister) Languages(ctx context.Context, files []*models.MediaFile) (map[int][]string, error) {
	ids := make([]int, len(files))
	for i, f := range files {
		ids[i] = f.ID
	}
	downloads, err := l.Reads.ListDownloadedSubtitlesForFiles(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("list downloaded subtitles: %w", err)
	}
	out := make(map[int][]string, len(files))
	for _, f := range files {
		set := map[string]struct{}{}
		add := func(tag string) {
			if key, err := LanguageKey(tag); err == nil && key != "" {
				set[key] = struct{}{}
			}
		}
		for i := range f.SubtitleTracks {
			if usableTrack(&f.SubtitleTracks[i]) {
				add(f.SubtitleTracks[i].Language)
			}
		}
		for i := range f.ExternalSubtitles {
			if usableSidecar(&f.ExternalSubtitles[i]) {
				add(f.ExternalSubtitles[i].Language)
			}
		}
		for i := range downloads[f.ID] {
			if usableDownload(&downloads[f.ID][i]) {
				add(downloads[f.ID][i].Language)
			}
		}
		if len(set) > 0 {
			out[f.ID] = slices.Sorted(maps.Keys(set))
		}
	}
	pictured, err := l.pictured(ctx, files, out)
	if err != nil {
		return nil, err
	}
	for _, id := range pictured {
		out[id] = append(out[id], pictureLanguage)
		slices.Sort(out[id])
	}
	return out, nil
}

// pictureLanguage is the one language picture tracks are offered in.
const pictureLanguage = "en"

// pictured returns the files that offer pictureLanguage through picture tracks
// alone: offered holds the languages of each file's text. A file whose last
// read of its present tracks failed is left out until its backoff ends.
func (l *Lister) pictured(ctx context.Context, files []*models.MediaFile, offered map[int][]string) ([]int, error) {
	var (
		tracked []*models.MediaFile
		ids     []int
	)
	for _, f := range files {
		if !slices.Contains(offered[f.ID], pictureLanguage) && len(pictureTracks(f, pictureLanguage)) > 0 {
			tracked, ids = append(tracked, f), append(ids, f.ID)
		}
	}
	if len(ids) == 0 || l.Rows == nil {
		return nil, nil
	}
	rows, now, err := l.Rows.Status(ctx, ids, pictureLanguage)
	if err != nil {
		return nil, fmt.Errorf("read transcripts of picture subtitles: %w", err)
	}
	var out []int
	for _, f := range tracked {
		row, found := rows[f.ID]
		refs := refsOf(l.pictureCandidates(f, pictureLanguage, row.Source))
		if len(refs) > 0 && !slices.Contains(out, f.ID) &&
			classify(row, found, now, IdentityOf(f), Describe(refs, row.Source.Skipped), PayloadVersion) != stateFailed {
			out = append(out, f.ID)
		}
	}
	return out, nil
}

// trackCandidates are the file's embedded tracks that usable accepts, as
// sources of kind: a regular track before a hearing-impaired one, then the lowest
// stream index.
func trackCandidates(file *models.MediaFile, language, kind string, usable func(*models.SubtitleTrack) bool) []Candidate {
	var out []Candidate
	for i := range file.SubtitleTracks {
		t := &file.SubtitleTracks[i]
		if !usable(t) || !sameLanguage(t.Language, language) {
			continue
		}
		ref := SourceRef{Kind: kind, StreamIndex: t.Index, ContainerTrackID: t.ContainerTrackID, Codec: t.Codec}
		if file.FileModifiedAt != nil {
			ref.FileModifiedAt = file.FileModifiedAt.UnixNano()
		}
		out = append(out, Candidate{Ref: ref, Track: t})
	}
	slices.SortStableFunc(out, func(a, b Candidate) int {
		if c := cmp.Compare(boolRank(a.Track.HearingImpaired), boolRank(b.Track.HearingImpaired)); c != 0 {
			return c
		}
		return cmp.Compare(a.Track.Index, b.Track.Index)
	})
	return out
}

// pictureTracks are the file's PGS tracks in language. The index finds PGS
// packets in Matroska only.
func pictureTracks(file *models.MediaFile, language string) []Candidate {
	if file.Container != "mkv" {
		return nil
	}
	return trackCandidates(file, language, KindPicture, usablePicture)
}

// pictureCandidates are the picture tracks this server can use: all of them
// when it reads pictures in language. A server that doesn't still uses the
// transcript another server read, or is reading, from one, so for it they are
// the tracks that row, the stored descriptor, names.
func (l *Lister) pictureCandidates(file *models.MediaFile, language string, row Source) []Candidate {
	tracks := pictureTracks(file, language)
	if l.readsPictures(language) {
		return tracks
	}
	if row.Chosen == nil || row.Chosen.Kind != KindPicture {
		return nil
	}
	return slices.DeleteFunc(tracks, func(c Candidate) bool {
		return c.Ref != *row.Chosen && !slices.Contains(row.Skipped, c.Ref)
	})
}

func (l *Lister) readsPictures(language string) bool {
	return l.Pictures != nil && l.Pictures.Reads(language)
}

// sidecarCandidates passes add the file's text sidecars that still exist, one
// stat each, with the same filters and order as trackCandidates (the
// file's own order within a rank), until add reports false. It reports
// whether add never did. A sidecar the stat cannot find is not a candidate; a
// context that ended is an error.
func sidecarCandidates(ctx context.Context, stat func(context.Context, string) (os.FileInfo, error),
	file *models.MediaFile, language string, row Source, timings map[subtitles.ExternalTimingKey]*subtitles.ExternalTiming,
	add func(Candidate) bool,
) (bool, error) {
	var picked []*models.ExternalSubtitle
	for i := range file.ExternalSubtitles {
		s := &file.ExternalSubtitles[i]
		if usableSidecar(s) && sameLanguage(s.Language, language) {
			picked = append(picked, s)
		}
	}
	slices.SortStableFunc(picked, func(a, b *models.ExternalSubtitle) int {
		return cmp.Compare(boolRank(a.HearingImpaired), boolRank(b.HearingImpaired))
	})
	known := knownRefs(row)
	for _, s := range picked {
		info, err := stat(ctx, s.Path)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return false, ctxErr
			}
			// A sidecar that cannot be statted now is not a source now.
			continue
		}
		ref := SourceRef{Kind: KindSidecar, Path: s.Path, Size: info.Size(), ModifiedAt: info.ModTime().UnixNano()}
		// The hash a build read stays valid while the file's size and
		// modification time are the ones it was read at.
		for _, k := range known {
			if k.Kind == KindSidecar && k.Path == ref.Path && k.Size == ref.Size && k.ModifiedAt == ref.ModifiedAt && k.ContentHash != "" {
				ref = withContent(ref, k.ContentHash, timings[subtitles.ExternalTimingKey{MediaFileID: file.ID, ContentSHA256: k.ContentHash}])
				break
			}
		}
		if !add(Candidate{Ref: ref, Sidecar: s}) {
			return false, nil
		}
	}
	return true, nil
}

// downloadedCandidates are the file's downloaded text subtitles in language:
// one a provider supplied before one Silo's AI made, then a regular one before
// a hearing-impaired one, then the lowest row ID.
func downloadedCandidates(subs []subtitles.DownloadedSubtitle, language string) []Candidate {
	var out []Candidate
	for i := range subs {
		d := &subs[i]
		if !usableDownload(d) || !sameLanguage(d.Language, language) {
			continue
		}
		out = append(out, Candidate{
			Ref:      SourceRef{Kind: KindDownloaded, DownloadID: d.ID, ContentHash: d.ContentSHA256, Revision: d.Revision},
			Download: d,
		})
	}
	slices.SortStableFunc(out, func(a, b Candidate) int {
		if c := cmp.Compare(boolRank(subtitles.IsAIProvider(a.Download.Provider)), boolRank(subtitles.IsAIProvider(b.Download.Provider))); c != 0 {
			return c
		}
		if c := cmp.Compare(boolRank(a.Download.HearingImpaired), boolRank(b.Download.HearingImpaired)); c != 0 {
			return c
		}
		return cmp.Compare(a.Download.ID, b.Download.ID)
	})
	return out
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}
