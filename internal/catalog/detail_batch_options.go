package catalog

import (
	"context"
	"fmt"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/overlays"
)

// DetailFileProjection narrows the media_files SELECT list for batched item
// details so callers avoid transferring large JSONB blobs (chapters,
// marker_segments, marker_thumbnails) and scanner-only metadata over the
// Postgres wire when they are not requested.
type DetailFileProjection struct {
	SkipChapters         bool
	SkipMarkers          bool
	SkipMarkerThumbnails bool
}

// fileVersionDetailBatchFetcher is the optional narrowed-projection batch form
// of FileVersionFetcher. Implementations omit scanner-only columns that
// buildMediaItemDetail never reads and honor proj to drop unrequested JSONB
// blobs.
type fileVersionDetailBatchFetcher interface {
	ListDetailFilesByContentIDs(ctx context.Context, contentIDs []string, proj DetailFileProjection) (map[string][]*models.MediaFile, error)
}

// ItemDetailBatchOptions leaves out the parts of a batched item detail that a
// list caller never reads. Each omitted part costs per-item work or Postgres
// wire bytes, so a card list that renders details should skip what it does not
// show. The zero value builds the full detail, and every part that is not
// skipped is identical to what GetItemDetailsByIDs returns.
type ItemDetailBatchOptions struct {
	// SkipCredits leaves Cast and Crew empty, and with them the audiobook and
	// ebook people built from the crew.
	SkipCredits bool
	// SkipFolderPaths leaves a series' FolderPaths empty. Resolving them costs
	// up to three queries per series, the last of which loads every episode
	// file when the series has no group or root claims.
	SkipFolderPaths bool
	// SkipSubtitleDefaults leaves a movie's effective subtitle defaults
	// (EffectiveSubtitle*) unset. Resolving them costs two queries per movie.
	SkipSubtitleDefaults bool
	// SkipPlaybackPreviews leaves each version's Trickplay and MarkerPreviews
	// unset, skipping the trickplay_sheets query and marker_thumbnails JSONB.
	SkipPlaybackPreviews bool
	// SkipChapters leaves each version's Chapters empty, omitting the chapters
	// JSONB column from media_files.
	SkipChapters bool
	// SkipMarkers leaves playback markers (Intro, Credits, Recap, Preview,
	// MarkerSegments) unset, omitting marker_segments JSONB and marker columns
	// from media_files.
	SkipMarkers bool
	// SkipAudioPreferences leaves EffectiveAudioTrackIndex and
	// EffectiveAudioLanguage unset, skipping batched user audio preference and
	// settings lookups. It does not apply to a movie whose subtitle defaults
	// are resolved (SkipSubtitleDefaults unset): those defaults are read
	// together with the audio preference, and clients pick the default
	// subtitle against the effective audio track, so that movie keeps both.
	SkipAudioPreferences bool
	// SkipRatingSources leaves RatingSources unset, skipping item_rating_sources.
	SkipRatingSources bool
	// forBookPage reads the editions of a book for its page. It leaves their
	// series and related rows empty, since the book has its own, and probes only
	// files that lack something the page shows.
	forBookPage bool
}

func (o ItemDetailBatchOptions) fileProjection() DetailFileProjection {
	return DetailFileProjection{
		SkipChapters:         o.SkipChapters,
		SkipMarkers:          o.SkipMarkers,
		SkipMarkerThumbnails: o.SkipPlaybackPreviews || o.SkipMarkers,
	}
}

func (s *DetailService) loadBatchDetailFiles(
	ctx context.Context,
	nonSeriesIDs []string,
	opts ItemDetailBatchOptions,
) (map[string][]*models.MediaFile, bool, error) {
	if detailFetcher, ok := s.fileFetcher.(fileVersionDetailBatchFetcher); ok {
		if len(nonSeriesIDs) == 0 {
			return nil, true, nil
		}
		filesByID, err := detailFetcher.ListDetailFilesByContentIDs(ctx, nonSeriesIDs, opts.fileProjection())
		return filesByID, true, err
	}
	if batchFetcher, ok := s.fileFetcher.(fileVersionBatchFetcher); ok {
		if len(nonSeriesIDs) == 0 {
			return nil, true, nil
		}
		filesByID, err := batchFetcher.ListByContentIDs(ctx, nonSeriesIDs)
		return filesByID, true, err
	}
	return nil, false, nil
}

// itemSideTables holds a page's remote videos, per-source ratings and local
// extras, which only movies and series carry.
type itemSideTables struct {
	haveVideos, haveRatingSources, haveExtras bool

	videos        map[string][]models.ItemVideo
	ratingSources map[string][]models.ItemRatingSource
	extras        map[string][]ExtraWithFile
}

// prefetchItemSideTables loads the side tables for every movie and series on
// the page, one query per table. A skipped table is marked as prefetched with
// no data so buildMediaItemDetail does not fall back to per-item lookups.
func (s *DetailService) prefetchItemSideTables(ctx context.Context, items []*models.MediaItem, opts ItemDetailBatchOptions) (itemSideTables, error) {
	tables := itemSideTables{
		haveVideos:        s.videoRepo != nil,
		haveRatingSources: s.ratingSourceRepo != nil || opts.SkipRatingSources,
		haveExtras:        s.extraRepo != nil,
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item.Type == playableTypeMovie || item.Type == playableTypeSeries {
			ids = append(ids, item.ContentID)
		}
	}
	if len(ids) == 0 {
		return tables, nil
	}
	var err error
	if s.videoRepo != nil {
		if tables.videos, err = s.videoRepo.ListByContentIDs(ctx, ids); err != nil {
			return tables, err
		}
	}
	if s.ratingSourceRepo != nil && !opts.SkipRatingSources {
		if tables.ratingSources, err = s.ratingSourceRepo.ListByContentIDs(ctx, ids); err != nil {
			return tables, err
		}
	}
	if s.extraRepo != nil {
		if tables.extras, err = s.extraRepo.ListWithFilesByParentIDs(ctx, ids); err != nil {
			return tables, err
		}
	}
	return tables, nil
}

// apply hands item's prefetched side tables to its detail build.
func (t itemSideTables) apply(pf *itemDetailPrefetch, item *models.MediaItem) {
	if item.Type != playableTypeMovie && item.Type != playableTypeSeries {
		return
	}
	id := item.ContentID
	pf.haveVideos, pf.videos = t.haveVideos, t.videos[id]
	pf.haveRatingSources, pf.ratingSources = t.haveRatingSources, t.ratingSources[id]
	pf.haveExtras, pf.extras = t.haveExtras, t.extras[id]
}

// populateMediaItemPlayback attaches file versions, playback variants,
// subtitles, markers, overlay summary, and movie subtitle defaults to detail.
func (s *DetailService) populateMediaItemPlayback(
	ctx context.Context,
	item *models.MediaItem,
	contentID string,
	filter AccessFilter,
	pf *itemDetailPrefetch,
	detail *ItemDetail,
) error {
	var files []*models.MediaFile
	if pf != nil && pf.haveFiles {
		files = pf.files
	} else {
		fetched, err := s.fileFetcher.GetByContentID(ctx, contentID)
		if err != nil {
			return fmt.Errorf("fetching file versions: %w", err)
		}
		files = fetched
	}

	if item.Type == playableTypeMovie {
		detail.EditionAliases = ResolveEditionAliases(files, filter)
	}
	files = FilterMediaFilesByAccess(files, filter)
	if item.Type == detailTypeAudiobook {
		sortAudiobookMediaFiles(files)
	}
	if pf != nil && pf.forBookPage {
		files = s.prepareEditionFiles(ctx, files)
	} else {
		files = s.prepareBrowseFiles(ctx, files)
	}
	if item.Type == detailTypeAudiobook {
		files = s.applyAudiobookChapterOverride(ctx, item.ContentID, files)
	}
	availability := s.trickplay
	if pf != nil {
		availability = pf.trickplay
	}
	// Movie pre-play selectors need the same effective subtitle defaults the
	// watch payload resolves — including any per-item override saved from a
	// previous play — so the item detail can't omit them. Scoped to movies:
	// episodes resolve theirs in buildEpisodeDetail, and other types have no
	// subtitle selector to feed.
	withSubtitleDefaults := item.Type == playableTypeMovie && (pf == nil || !pf.skipSubtitleDefaults)
	var subtitles subtitleDefaults
	subtitlesResolved := false
	skipAudioPrefs := pf != nil && pf.skipAudioPreferences && !withSubtitleDefaults
	var audioResolver *audioPrefResolver
	if pf != nil {
		audioResolver = pf.audioResolver
	}
	if audioResolver == nil && !skipAudioPrefs {
		audioResolver = s.newAudioPrefResolver(ctx, filter, item.ContentID).withOriginalLanguage(item.OriginalLanguage)
		if withSubtitleDefaults {
			subtitles, subtitlesResolved = s.prefetchMoviePlaybackDefaults(ctx, filter, item, files, audioResolver)
		}
	}
	detail.Versions, detail.PlaybackVariants, detail.Subtitles, detail.Intro, detail.Credits, detail.Recap, detail.Preview = s.buildPlaybackInfoWithOptions(
		ctx, files, filter, audioResolver, availability, playbackInfoOptions{
			markerPreviews:       pf == nil || !pf.skipMarkerPreviews,
			skipChapters:         pf != nil && pf.skipChapters,
			skipMarkers:          pf != nil && pf.skipMarkers,
			skipAudioPreferences: skipAudioPrefs,
		}, detail.EditionAliases,
	)
	sortVideoVersions(item.Type, detail.Versions)
	detail.OverlaySummary = overlays.BuildSummary(files)
	if withSubtitleDefaults {
		if !subtitlesResolved {
			subtitles = s.effectiveSubtitleDefaults(ctx, filter, item.ContentID, files)
		}
		subtitles.applyToItemDetail(detail)
	}
	return nil
}

type fileVersionMarkers struct {
	intro, credits, recap, preview *Marker
	segments                       []models.MarkerSegment
}

func extractFileVersionMarkers(
	f *models.MediaFile,
	skip bool,
	firstIntro, firstCredits, firstRecap, firstPreview **Marker,
) fileVersionMarkers {
	if skip {
		return fileVersionMarkers{}
	}
	m := fileVersionMarkers{
		intro:    markerFromFile(f, markerKindIntro),
		credits:  markerFromFile(f, markerKindCredits),
		recap:    markerFromFile(f, markerKindRecap),
		preview:  markerFromFile(f, markerKindPreview),
		segments: models.EffectiveMarkerSegments(f),
	}
	if m.intro != nil && *firstIntro == nil {
		*firstIntro = m.intro
	}
	if m.credits != nil && *firstCredits == nil {
		*firstCredits = m.credits
	}
	if m.recap != nil && *firstRecap == nil {
		*firstRecap = m.recap
	}
	if m.preview != nil && *firstPreview == nil {
		*firstPreview = m.preview
	}
	return m
}

func collectVersionSubtitleInfo(f *models.MediaFile, subtitleSet map[string]SubtitleInfo) {
	for _, sub := range f.SubtitleTracks {
		key := fmt.Sprintf("embedded:%s:%s:%v:%v", sub.Language, sub.Codec, sub.Forced, sub.HearingImpaired)
		if _, exists := subtitleSet[key]; !exists {
			subtitleSet[key] = SubtitleInfo{
				Source:          "embedded",
				Language:        sub.Language,
				Codec:           sub.Codec,
				Forced:          sub.Forced,
				HearingImpaired: sub.HearingImpaired,
				Title:           sub.Title,
			}
		}
	}
	for _, sub := range f.ExternalSubtitles {
		key := fmt.Sprintf("external:%s:%s:%v:%v", sub.Language, sub.Format, sub.Forced, sub.HearingImpaired)
		if _, exists := subtitleSet[key]; !exists {
			subtitleSet[key] = SubtitleInfo{
				Source:          subtitleSourceExternal,
				Language:        sub.Language,
				Codec:           sub.Format,
				Forced:          sub.Forced,
				HearingImpaired: sub.HearingImpaired,
			}
		}
	}
}
