package abs

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
)

// RSS feeds follow Audiobookshelf's RSSFeedController and RssFeedManager: an
// administrator opens a public podcast feed for a book, a collection, or a
// series; GET /feed/{slug} serves it to anyone with the link; closing deletes
// it. Every /api/feeds route answers 403 to anyone but an administrator,
// which in Silo is the acting administrator (requireABSWrite).
//
// A feed's episodes are its books' audio tracks, built on every read from
// what the feed's owner may read now, so a book added to a collection or
// series joins its feed and one the owner can no longer see leaves it.
// Audiobookshelf stores the episodes and rebuilds them when the entity
// changes; the result is the same.

// feedOpenBody is the body of the open routes (RssFeedManager options).
type feedOpenBody struct {
	ServerAddress   any `json:"serverAddress"`
	Slug            any `json:"slug"`
	MetadataDetails *struct {
		PreventIndexing *bool `json:"preventIndexing"`
		OwnerName       any   `json:"ownerName"`
		OwnerEmail      any   `json:"ownerEmail"`
	} `json:"metadataDetails"`
}

// nonEmptyString is v when it is a non-empty JSON string.
func nonEmptyString(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok && s != ""
}

// feedOptions applies RssFeedManager.getFeedOptionsFromReqOptions to f:
// indexing is prevented unless the body turns it off, and the owner name
// and email are kept when they are non-empty strings.
func (b feedOpenBody) feedOptions(f *RSSFeed) {
	f.PreventIndexing = true
	if b.MetadataDetails == nil {
		return
	}
	if p := b.MetadataDetails.PreventIndexing; p != nil && !*p {
		f.PreventIndexing = false
	}
	if s, ok := nonEmptyString(b.MetadataDetails.OwnerName); ok {
		f.OwnerName = &s
	}
	if s, ok := nonEmptyString(b.MetadataDetails.OwnerEmail); ok {
		f.OwnerEmail = &s
	}
}

// handleListRSSFeeds — GET /api/feeds: every open feed, as
// {feeds: [Feed.toOldJSON], minified: [Feed.toOldJSONMinified]}.
func (h *Handler) handleListRSSFeeds(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	if !h.requireABSWrite(w, r, a) {
		return
	}
	feeds := []RSSFeed{}
	if h.deps.RSSFeedStore != nil {
		rows, err := h.deps.RSSFeedStore.ListFeeds(r.Context())
		if err != nil {
			slog.ErrorContext(r.Context(), "abs feed list failed", "component", "audiobooks", "err", err)
			writeABSStatus(w, http.StatusInternalServerError)
			return
		}
		feeds = rows
	}
	full := make([]rssFeedJSON, 0, len(feeds))
	minified := make([]rssFeedMinifiedJSON, 0, len(feeds))
	for _, f := range feeds {
		obj, err := h.rssFeedFull(r.Context(), f)
		if err != nil {
			slog.ErrorContext(r.Context(), "abs feed list entity failed", "component", "audiobooks", "err", err, "feed", f.ID)
			writeABSStatus(w, http.StatusInternalServerError)
			return
		}
		full = append(full, obj)
		minified = append(minified, rssFeedMinified(f))
	}
	writeJSON(w, http.StatusOK, map[string]any{"feeds": full, "minified": minified})
}

// rssFeedFull is Feed.toOldJSON, its episodes built from what the feed's
// owner may read now. A feed whose owner or entity is gone lists no episodes.
func (h *Handler) rssFeedFull(ctx context.Context, f RSSFeed) (rssFeedJSON, error) {
	var src feedSource
	if access, ok, err := h.ownerAccess(ctx, f.UserID, f.ProfileID); err != nil {
		return rssFeedJSON{}, err
	} else if ok {
		if src, _, err = h.loadFeedSource(ctx, f.UserID, f.ProfileID, f.EntityType, f.EntityID, access); err != nil {
			return rssFeedJSON{}, err
		}
	}
	return rssFeedFullJSON(f, src), nil
}

// ownerAccess resolves the access of the administrator who opened a public
// capability (a feed or a share). ok is false when the owner is gone or no
// longer an acting administrator.
func (h *Handler) ownerAccess(ctx context.Context, userID, profileID string) (catalog.AccessFilter, bool, error) {
	if h.deps.AccessResolver == nil {
		return catalog.AccessFilter{}, false, nil
	}
	access, actingAdmin, err := h.deps.AccessResolver.ResolveABSOwnerAccess(ctx, userID, profileID)
	if errors.Is(err, ErrOwnerUnavailable) {
		return catalog.AccessFilter{}, false, nil
	}
	if err != nil {
		return catalog.AccessFilter{}, false, err
	}
	return access, actingAdmin, nil
}

// handleOpenItemFeed — POST /api/feeds/item/{itemId}/open
// (RSSFeedController.openRSSFeedForItem).
func (h *Handler) handleOpenItemFeed(w http.ResponseWriter, r *http.Request) {
	h.openFeed(w, r, FeedEntityLibraryItem, chi.URLParam(r, "itemId"))
}

// handleOpenCollectionFeed — POST /api/feeds/collection/{collectionId}/open.
func (h *Handler) handleOpenCollectionFeed(w http.ResponseWriter, r *http.Request) {
	h.openFeed(w, r, FeedEntityCollection, chi.URLParam(r, "collectionId"))
}

// handleOpenSeriesFeed — POST /api/feeds/series/{seriesId}/open.
func (h *Handler) handleOpenSeriesFeed(w http.ResponseWriter, r *http.Request) {
	h.openFeed(w, r, FeedEntitySeries, seriesURLID(r, "seriesId"))
}

// openFeed opens a feed for an entity in Audiobookshelf's order of checks.
// A book is looked up before the body is read; a collection or series after
// the body and the slug, as RSSFeedController does. A public feed hands its
// files to any podcast app, so opening one is also a download: an
// administrator Silo's download rules refuse gets 403.
func (h *Handler) openFeed(w http.ResponseWriter, r *http.Request, entityType, entityID string) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	if !h.requireABSWrite(w, r, a) {
		return
	}
	if h.deps.RSSFeedStore == nil {
		writeABSStatus(w, http.StatusServiceUnavailable)
		return
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return
	}
	isItem := entityType == FeedEntityLibraryItem
	var src feedSource
	if isItem {
		if src, ok = h.openFeedSource(w, r, a, entityType, entityID, access); !ok {
			return
		}
	}

	var body feedOpenBody
	_ = decodeABSBody(r, &body)
	serverAddress, okAddr := nonEmptyString(body.ServerAddress)
	slug, okSlug := nonEmptyString(body.Slug)
	if !okAddr || !okSlug || !validFeedSlug(slug) {
		writeABSText(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	if isItem && (len(src.books) == 0 || len(src.books[0].li.Media.Tracks) == 0) {
		writeABSText(w, http.StatusBadRequest, "Item has no audio tracks")
		return
	}
	if !h.feedSlugFree(w, r, slug) {
		return
	}
	if !isItem {
		if src, ok = h.openFeedSource(w, r, a, entityType, entityID, access); !ok {
			return
		}
		if len(src.books) == 0 {
			writeABSText(w, http.StatusBadRequest, feedEntityNoun(entityType)+" has no audio tracks")
			return
		}
	}
	if err := h.checkDownload(r.Context(), a.UserID); err != nil {
		if !downloadRefused(err) {
			slog.ErrorContext(r.Context(), "abs feed open: download check failed", "component", "audiobooks", "err", err, "user", a.UserID)
		}
		writeABSStatus(w, http.StatusForbidden)
		return
	}

	f := RSSFeed{
		ID:            uuid.NewString(),
		UserID:        a.UserID,
		ProfileID:     a.ProfileID,
		EntityType:    entityType,
		EntityID:      src.entityID,
		Slug:          slug,
		ServerAddress: serverAddress,
		Title:         src.title,
		Description:   src.description,
	}
	if entityType == FeedEntityCollection {
		f.CollectionUserID = src.collectionUserID
	}
	body.feedOptions(&f)
	if err := h.deps.RSSFeedStore.CreateFeed(r.Context(), f); err != nil {
		if errors.Is(err, ErrSlugInUse) {
			writeABSText(w, http.StatusBadRequest, "Slug already in use")
			return
		}
		slog.ErrorContext(r.Context(), "abs feed open: create failed", "component", "audiobooks", "err", err)
		writeABSText(w, http.StatusInternalServerError, "Failed to open RSS feed")
		return
	}
	h.emitRSSFeed(r.Context(), f, src, socketRSSFeedOpen)
	writeJSON(w, http.StatusOK, struct {
		Feed rssFeedMinifiedJSON `json:"feed"`
	}{rssFeedMinified(f)})
}

// feedEntityNoun names a collection or series feed's entity in
// Audiobookshelf's messages.
func feedEntityNoun(entityType string) string {
	if entityType == FeedEntitySeries {
		return "Series"
	}
	return "Collection"
}

// openFeedSource loads the entity a feed is being opened for, answering
// 404 when the caller cannot see it. On false the response is written.
func (h *Handler) openFeedSource(w http.ResponseWriter, r *http.Request, a ctxAuth, entityType, entityID string, access catalog.AccessFilter) (feedSource, bool) {
	src, found, err := h.loadFeedSource(r.Context(), a.UserID, a.ProfileID, entityType, entityID, access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs feed open: entity failed", "component", "audiobooks", "err", err, "type", entityType, "id", entityID)
		writeABSStatus(w, http.StatusInternalServerError)
		return feedSource{}, false
	}
	if !found {
		writeABSStatus(w, http.StatusNotFound)
		return feedSource{}, false
	}
	return src, true
}

// feedSlugFree answers 400 "Slug already in use" when a feed has slug. On
// false the response is written.
func (h *Handler) feedSlugFree(w http.ResponseWriter, r *http.Request, slug string) bool {
	_, err := h.deps.RSSFeedStore.GetFeedBySlug(r.Context(), slug)
	switch {
	case err == nil:
		writeABSText(w, http.StatusBadRequest, "Slug already in use")
		return false
	case !errors.Is(err, ErrNotFound):
		slog.ErrorContext(r.Context(), "abs feed open: slug check failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return false
	}
	return true
}

// handleCloseFeed — POST /api/feeds/{id}/close: deletes the feed, 200 "OK".
func (h *Handler) handleCloseFeed(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	if !h.requireABSWrite(w, r, a) {
		return
	}
	if h.deps.RSSFeedStore == nil {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	// Read the feed first: rss_feed_closed names it.
	feed, feedErr := h.deps.RSSFeedStore.GetFeed(r.Context(), chi.URLParam(r, "id"))
	removed, err := h.deps.RSSFeedStore.DeleteFeed(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		slog.ErrorContext(r.Context(), "abs feed close failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if !removed {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	if feedErr == nil {
		h.emitRSSFeedClosed(r.Context(), a, feed)
	}
	writeABSOK(w)
}

// feedBook is one book a feed serves, with its files and expanded item.
type feedBook struct {
	item  *models.MediaItem
	files []*models.MediaFile
	li    LibraryItem
}

// feedSource is what a feed's entity serves now: Feed.getFeedObjFor* and
// the books whose tracks become its episodes.
type feedSource struct {
	entityID         string
	collectionUserID string
	title            string
	description      *string
	author           string
	language         *string
	explicit         bool
	link             string
	cover            *models.MediaItem
	updatedAt        time.Time
	pubDateStart     time.Time
	// books are the entity's books in order; for a collection or series
	// only those with audio tracks, as Audiobookshelf's booksWithTracks.
	books []feedBook
}

// loadFeedSource reads a feed entity as the principal (userID, profileID)
// with access may see it. found is false when there is no such entity, or
// the principal may not see it.
func (h *Handler) loadFeedSource(ctx context.Context, userID, profileID, entityType, entityID string, access catalog.AccessFilter) (src feedSource, found bool, err error) {
	switch entityType {
	case FeedEntityLibraryItem:
		item, err := h.deps.MediaStore.GetAudiobookByID(ctx, entityID, access)
		if errors.Is(err, ErrNotFound) || (err == nil && item == nil) {
			return feedSource{}, false, nil
		}
		if err != nil {
			return feedSource{}, false, err
		}
		files, err := h.deps.MediaStore.GetMediaFiles(ctx, entityID, access)
		if err != nil {
			return feedSource{}, false, err
		}
		book := h.feedBookFor(ctx, item, files, access)
		meta := book.li.Media.Metadata
		src = feedSource{
			entityID:     item.ContentID,
			title:        item.Title,
			description:  meta.Description,
			author:       meta.AuthorName,
			language:     meta.Language,
			explicit:     meta.Explicit,
			link:         "/item/" + item.ContentID,
			updatedAt:    item.UpdatedAt,
			pubDateStart: itemAddedAt(item),
			books:        []feedBook{book},
		}
		if item.PosterPath != "" {
			src.cover = item
		}
		return src, true, nil
	case FeedEntityCollection:
		if h.deps.CollectionStore == nil {
			return feedSource{}, false, nil
		}
		c, err := h.deps.CollectionStore.GetCollection(ctx, entityID)
		if errors.Is(err, ErrNotFound) || (err == nil && !collectionVisibleTo(c, ctxAuth{UserID: userID, ProfileID: profileID})) {
			return feedSource{}, false, nil
		}
		if err != nil {
			return feedSource{}, false, err
		}
		rows, err := h.deps.CollectionStore.ListCollectionItems(ctx, c.ID)
		if err != nil {
			return feedSource{}, false, err
		}
		ids := make([]string, len(rows))
		for i, it := range rows {
			ids[i] = it.LibraryItemID
		}
		items, err := h.orderedAudiobooks(ctx, ids, access)
		if err != nil {
			return feedSource{}, false, err
		}
		description := c.Description
		src = feedSource{
			entityID:         c.ID,
			collectionUserID: c.UserID,
			title:            c.Name,
			description:      &description,
			link:             "/collection/" + c.ID,
			updatedAt:        c.UpdatedAt,
		}
		if err := h.addFeedBooks(ctx, &src, items, access); err != nil {
			return feedSource{}, false, err
		}
		return src, true, nil
	case FeedEntitySeries:
		s, err := h.deps.MediaStore.GetSeriesByName(ctx, entityID, access)
		if errors.Is(err, ErrNotFound) {
			return feedSource{}, false, nil
		}
		if err != nil {
			return feedSource{}, false, err
		}
		description := ""
		src = feedSource{
			entityID:    s.ID,
			title:       s.Name,
			description: &description,
			updatedAt:   s.UpdatedAt,
		}
		if err := h.addFeedBooks(ctx, &src, s.Books, access); err != nil {
			return feedSource{}, false, err
		}
		if len(src.books) > 0 {
			src.link = "/library/" + src.books[0].li.LibraryID + "/series/" + s.ID
		}
		return src, true, nil
	default:
		return feedSource{}, false, nil
	}
}

// addFeedBooks adds the books of a collection or series that have audio
// tracks to src, with the feed fields Audiobookshelf derives from them: the
// first three author names, explicit when any book is, the first cover, the
// latest change, and the earliest added book as the first episode's date.
func (h *Handler) addFeedBooks(ctx context.Context, src *feedSource, items []*models.MediaItem, access catalog.AccessFilter) error {
	if len(items) == 0 {
		return nil
	}
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.ContentID
	}
	filesByID, err := h.deps.MediaStore.GetMediaFilesForAudiobooks(ctx, ids, access)
	if err != nil {
		return err
	}
	libs, err := h.deps.MediaStore.ListAudiobookLibraries(ctx, access)
	if err != nil {
		return err
	}
	var authors []string
	for _, item := range items {
		book := feedBookWithLibraries(item, filesByID[item.ContentID], libs)
		if len(book.li.Media.Tracks) == 0 {
			continue
		}
		src.books = append(src.books, book)
		for _, au := range book.li.Media.Metadata.Authors {
			if !slices.Contains(authors, au.Name) {
				authors = append(authors, au.Name)
			}
		}
		src.explicit = src.explicit || book.li.Media.Metadata.Explicit
		if src.cover == nil && item.PosterPath != "" {
			src.cover = item
		}
		if item.UpdatedAt.After(src.updatedAt) {
			src.updatedAt = item.UpdatedAt
		}
		if added := itemAddedAt(item); src.pubDateStart.IsZero() || added.Before(src.pubDateStart) {
			src.pubDateStart = added
		}
	}
	src.author = strings.Join(authors[:min(3, len(authors))], ", ")
	if len(authors) > 3 {
		src.author += " & more"
	}
	return nil
}

// feedBookFor expands one book of a feed or share in the library that holds
// its files without walking the book's folder on disk.
func (h *Handler) feedBookFor(ctx context.Context, item *models.MediaItem, files []*models.MediaFile, access catalog.AccessFilter) feedBook {
	libs, _ := h.deps.MediaStore.ListAudiobookLibraries(ctx, access)
	return feedBookWithLibraries(item, files, libs)
}

func feedBookWithLibraries(item *models.MediaItem, files []*models.MediaFile, libs []AudiobookLibrary) feedBook {
	lib := pickLibrary(libs, files)
	li := siloItemToLibraryItem(item, lib, "")
	root := itemRootPath(files)
	if root == "" && item.AudiobookFiles != nil {
		root = item.AudiobookFiles.RootPath
	}
	isFile := len(files) == 1 && files[0] != nil && files[0].FilePath == root
	if root != "" {
		setItemRoot(&li, lib, root, isFile)
	}
	pathTitle, pathYear := bookPathTitleYear(li.RelPath, isFile)
	audioFiles := buildAudioFiles(root, files, pathTitle, pathYear)
	tracks := buildTracks(item.ContentID, audioFiles)
	duration := 0.0
	for _, t := range tracks {
		duration += t.Duration
	}
	if duration == 0 {
		duration = li.Media.Duration
	}
	li.Media.AudioFiles = audioFiles
	li.Media.Tracks = tracks
	li.Media.Chapters = buildChapters(item.Title, audioFiles)
	if chapters := adminChapters(item); chapters != nil {
		li.Media.Chapters = chapters
	}
	li.Media.NumTracks = len(tracks)
	li.Media.NumAudioFiles = len(audioFiles)
	li.Media.NumChapters = len(li.Media.Chapters)
	li.Media.Duration = duration
	return feedBook{item: item, files: files, li: li}
}

func validFeedSlug(slug string) bool {
	if slug == "" || len(slug) > 128 || slug == "." || slug == ".." || strings.Contains(slug, "..") {
		return false
	}
	for _, r := range slug {
		if r <= 0x20 || r == 0x7f || r == '/' || r == '\\' || r == '?' || r == '#' {
			return false
		}
	}
	return true
}

// itemAddedAt is when the book was added, Audiobookshelf's
// libraryItem.createdAt.
func itemAddedAt(item *models.MediaItem) time.Time {
	if item.AddedAt != nil {
		return *item.AddedAt
	}
	return item.UpdatedAt
}

// feedEpisode is one FeedEpisode: an audio track of one of the feed's books.
type feedEpisode struct {
	id          string
	title       string
	description string
	url         string
	mimeType    string
	size        int64
	pubDate     string
	link        string
	author      string
	explicit    bool
	duration    float64
	file        *models.MediaFile
	fullPath    string
}

// episodes are the feed's episodes in track order
// (FeedEpisode.createFromAudiobookTracks / createFromBooks). An episode's ID
// is its media file's ID, stable for as long as the file is, and its
// publication dates step one minute per track from the first book's added
// date so podcast apps keep the order.
func (src feedSource) episodes(f RSSFeed) []feedEpisode {
	var out []feedEpisode
	offsetIndex := 0
	for _, b := range src.books {
		media := b.li.Media
		useChapterTitles := useChapterTitlesForEpisodes(media.Tracks, media.Chapters)
		description := ""
		if media.Metadata.Description != nil {
			description = *media.Metadata.Description
		}
		for _, t := range media.Tracks {
			if t.Index < 1 || t.Index > len(b.files) {
				continue
			}
			file := b.files[t.Index-1]
			id := strconv.Itoa(file.ID)
			ext := path.Ext(t.Metadata.Filename)
			title := strings.TrimSuffix(t.Metadata.Filename, ext)
			if len(media.AudioFiles) == 1 {
				title = b.item.Title
			} else if useChapterTitles {
				for _, ch := range media.Chapters {
					if math.Abs(ch.Start-t.StartOffset) < 1 && ch.Title != "" {
						title = ch.Title
						break
					}
				}
			}
			pub := src.pubDateStart.Add(time.Duration(offsetIndex) * time.Minute)
			offsetIndex++
			out = append(out, feedEpisode{
				id:          id,
				title:       title,
				description: description,
				url:         f.feedURL() + "/item/" + id + "/media" + ext,
				mimeType:    t.MimeType,
				size:        t.Metadata.Size,
				pubDate:     pub.UTC().Format(http.TimeFormat),
				link:        src.link,
				author:      src.author,
				explicit:    media.Metadata.Explicit,
				duration:    t.Duration,
				file:        file,
				fullPath:    t.Metadata.Path,
			})
		}
	}
	return out
}

// useChapterTitlesForEpisodes is FeedEpisode.checkUseChapterTitlesForEpisodes:
// episodes take chapter titles when each track starts within a second of
// its own chapter.
func useChapterTitlesForEpisodes(tracks []AudioTrack, chapters []ChapterABS) bool {
	if len(tracks) != len(chapters) {
		return false
	}
	for i := range tracks {
		if math.Abs(chapters[i].Start-tracks[i].StartOffset) >= 1 {
			return false
		}
	}
	return true
}

// imageURL is Feed.getFeedImageURL: the feed's cover route, or ABS's logo
// when its books have no cover.
func (src feedSource) imageURL(f RSSFeed) string {
	if src.cover == nil {
		return "/Logo.png"
	}
	ext := filepath.Ext(src.cover.PosterPath)
	if ext == "" {
		ext = ".jpg"
	}
	return f.feedURL() + "/cover" + ext + "?ts=" + strconv.FormatInt(src.updatedAt.UnixMilli(), 10)
}

// rssFeedFullJSON builds Feed.toOldJSON from the stored feed and its source.
func rssFeedFullJSON(f RSSFeed, src feedSource) rssFeedJSON {
	title, description := f.Title, f.Description
	if src.entityID != "" {
		title, description = src.title, src.description
	}
	out := rssFeedJSON{
		ID:         f.ID,
		Slug:       f.Slug,
		UserID:     f.UserID,
		EntityType: f.EntityType,
		EntityID:   f.EntityID,
		Meta: rssFeedMetaJSON{
			Title:           title,
			Description:     description,
			Author:          src.author,
			ImageURL:        src.imageURL(f),
			FeedURL:         f.feedURL(),
			Link:            src.link,
			Explicit:        src.explicit,
			Type:            "serial",
			Language:        src.language,
			PreventIndexing: f.PreventIndexing,
			OwnerName:       f.OwnerName,
			OwnerEmail:      f.OwnerEmail,
		},
		ServerAddress: f.ServerAddress,
		FeedURL:       f.feedURL(),
		Episodes:      []rssFeedEpisodeRow{},
		CreatedAt:     f.CreatedAt.UnixMilli(),
		UpdatedAt:     f.UpdatedAt.UnixMilli(),
	}
	if !src.updatedAt.IsZero() {
		ms := src.updatedAt.UnixMilli()
		out.EntityUpdatedAt = &ms
	}
	if src.cover != nil {
		out.CoverPath = itemCoverPath(src.cover, "")
	}
	for _, ep := range src.episodes(f) {
		out.Episodes = append(out.Episodes, rssFeedEpisodeRow{
			ID:          ep.id,
			Title:       ep.title,
			Description: ep.description,
			Enclosure:   rssFeedEnclosureJSON{URL: ep.url, Size: ep.size, Type: ep.mimeType},
			PubDate:     ep.pubDate,
			Link:        ep.link,
			Author:      ep.author,
			Explicit:    ep.explicit,
			Duration:    ep.duration,
			FullPath:    ep.fullPath,
		})
	}
	return out
}

// entityFeeds returns the minified feed of each of ids that has one, for
// include=rssfeed. A failed read is logged and yields none, so the listing
// still answers.
func (h *Handler) entityFeeds(ctx context.Context, entityType string, ids []string) map[string]RSSFeed {
	if h.deps.RSSFeedStore == nil || len(ids) == 0 {
		return nil
	}
	feeds, err := h.deps.RSSFeedStore.FeedsForEntities(ctx, entityType, ids)
	if err != nil {
		slog.WarnContext(ctx, "abs rss feed lookup failed", "component", "audiobooks", "type", entityType, "err", err)
		return nil
	}
	return feeds
}

// entityFeedMinified is the minified feed of one entity, or nil.
func (h *Handler) entityFeedMinified(ctx context.Context, entityType, id string) *rssFeedMinifiedJSON {
	f, ok := h.entityFeeds(ctx, entityType, []string{id})[id]
	if !ok {
		return nil
	}
	out := rssFeedMinified(f)
	return &out
}

// ---------------------------------------------------------------------------
// Public feed routes — the slug is the capability, no auth.
// ---------------------------------------------------------------------------

// handlePublicFeed — GET /feed/{slug} (and Silo's /feed/{slug}.xml): the
// feed as RSS 2.0 with iTunes tags, as Audiobookshelf's Feed.buildXml writes
// it.
func (h *Handler) handlePublicFeed(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	// Chi's legacy /feed/{slug}.xml route strips ".xml" from the param; check
	// the full segment first so a feed whose slug ends in ".xml" resolves.
	if strings.HasSuffix(r.URL.Path, ".xml") && !strings.HasSuffix(slug, ".xml") {
		slug += ".xml"
	}
	f, src, ok := h.resolvePublicFeedSource(w, r, slug, true)
	if !ok {
		return
	}
	hostPrefix := strings.TrimRight(strings.TrimSpace(f.ServerAddress), "/")
	if hostPrefix == "" {
		hostPrefix = h.absBaseURL(r)
	}
	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	_, _ = w.Write([]byte(renderFeedXML(f, src, hostPrefix, time.Now())))
}

// handlePublicFeedCover — GET /feed/{slug}/cover*: the cover of the feed's
// first book that has one, served as the item cover route serves it.
func (h *Handler) handlePublicFeedCover(w http.ResponseWriter, r *http.Request) {
	_, src, ok := h.resolvePublicFeedSource(w, r, chi.URLParam(r, "slug"), false)
	if !ok {
		return
	}
	if src.cover == nil {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	h.redirectToCover(w, r, src.cover.PosterPath)
}

// redirectToCover answers with a redirect to a stored poster, as the item
// cover route does, or 404 when it cannot be resolved.
func (h *Handler) redirectToCover(w http.ResponseWriter, r *http.Request, posterPath string) {
	target := posterPath
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		target = ""
		if h.deps.CoverResolver != nil && posterPath != "" {
			target = h.deps.CoverResolver(r.Context(), posterPath, "original")
		}
	}
	if target == "" {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	http.Redirect(w, r, target, http.StatusFound)
}

// handlePublicFeedFile — GET /feed/{slug}/item/{episodeId}/* and Silo's
// earlier /feed/{slug}/file/{ino}: streams one episode's audio file.
func (h *Handler) handlePublicFeedFile(w http.ResponseWriter, r *http.Request) {
	f, src, ok := h.resolvePublicFeedSource(w, r, chi.URLParam(r, "slug"), false)
	if !ok {
		return
	}
	id := chi.URLParam(r, "episodeId")
	if id == "" {
		id = chi.URLParam(r, "ino")
	}
	eps := src.episodes(f)
	i := slices.IndexFunc(eps, func(ep feedEpisode) bool { return ep.id == id })
	if i < 0 {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	mf := eps[i].file
	// The slug is the capability and there is no authenticated caller, so
	// the transfer's subject is the feed's owner.
	attachABSTransfer(r.Context(), f.UserID, f.ProfileID, mf.ID)
	if ct := audioContentType(filepath.Ext(mf.FilePath)); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	http.ServeFile(w, r, fspath.Decode(mf.FilePath))
}

func (h *Handler) reserveFeedAttempt(w http.ResponseWriter, r *http.Request) bool {
	if h.feedAttempts == nil {
		return true
	}
	retry, ok := h.feedAttempts.Reserve(r.Context(), "abs_feed:"+clientIP(r))
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(ratelimit.RetryAfterSeconds(retry)))
		writeABSText(w, http.StatusTooManyRequests, "Too many requests, please try again later.")
		return false
	}
	return true
}

// resolvePublicFeedSource loads the feed for slug and what it serves. The
// slug grants no access of its own: the feed serves only what its owner
// could read through the authenticated routes today, and only while the
// owner is an acting administrator who may download. An unknown slug, an
// owner who no longer qualifies, and an entity the owner can no longer see
// all answer the same 404. On false the response is written.
func (h *Handler) resolvePublicFeedSource(w http.ResponseWriter, r *http.Request, slug string, allowXMLSuffix bool) (RSSFeed, feedSource, bool) {
	ctx := r.Context()
	if h.deps.RSSFeedStore == nil || h.deps.AccessResolver == nil {
		writeABSStatus(w, http.StatusNotFound)
		return RSSFeed{}, feedSource{}, false
	}
	if !h.reserveFeedAttempt(w, r) {
		return RSSFeed{}, feedSource{}, false
	}
	f, err := h.deps.RSSFeedStore.GetFeedBySlug(ctx, slug)
	if errors.Is(err, ErrNotFound) && allowXMLSuffix && strings.HasSuffix(slug, ".xml") {
		if trimmed := strings.TrimSuffix(slug, ".xml"); trimmed != "" {
			f, err = h.deps.RSSFeedStore.GetFeedBySlug(ctx, trimmed)
		}
	}
	if errors.Is(err, ErrNotFound) {
		writeABSStatus(w, http.StatusNotFound)
		return RSSFeed{}, feedSource{}, false
	}
	if err != nil {
		slog.ErrorContext(ctx, "abs public feed get failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return RSSFeed{}, feedSource{}, false
	}
	access, ok, err := h.ownerAccess(ctx, f.UserID, f.ProfileID)
	if err != nil {
		slog.ErrorContext(ctx, "abs public feed owner access failed", "component", "audiobooks", "err", err, "feed", f.ID)
		writeABSStatus(w, http.StatusInternalServerError)
		return RSSFeed{}, feedSource{}, false
	}
	if !ok {
		writeABSStatus(w, http.StatusNotFound)
		return RSSFeed{}, feedSource{}, false
	}
	if err := h.checkDownload(ctx, f.UserID); err != nil {
		if downloadRefused(err) {
			writeABSStatus(w, http.StatusNotFound)
		} else {
			slog.ErrorContext(ctx, "abs public feed owner download check failed", "component", "audiobooks", "err", err, "feed", f.ID)
			writeABSStatus(w, http.StatusInternalServerError)
		}
		return RSSFeed{}, feedSource{}, false
	}
	src, found, err := h.loadFeedSource(ctx, f.UserID, f.ProfileID, f.EntityType, f.EntityID, access)
	if err != nil {
		slog.ErrorContext(ctx, "abs public feed entity failed", "component", "audiobooks", "err", err, "feed", f.ID)
		writeABSStatus(w, http.StatusInternalServerError)
		return RSSFeed{}, feedSource{}, false
	}
	if !found {
		writeABSStatus(w, http.StatusNotFound)
		return RSSFeed{}, feedSource{}, false
	}
	return f, src, true
}

// renderFeedXML writes the feed as Audiobookshelf's Feed.buildXml does with
// the node "rss" package: namespaces, channel fields and item fields in the
// same order. hostPrefix is the server address requests reach.
func renderFeedXML(f RSSFeed, src feedSource, hostPrefix string, now time.Time) string {
	title := src.title
	description := ""
	if src.description != nil {
		description = *src.description
	}
	channelDescription := description
	if channelDescription == "" {
		channelDescription = title
	}
	author := src.author
	language := "en"
	if src.language != nil && *src.language != "" {
		language = *src.language
	}
	site := hostPrefix + src.link
	image := hostPrefix + src.imageURL(f)
	feed := hostPrefix + f.feedURL()

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
	b.WriteString(`<rss xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:content="http://purl.org/rss/1.0/modules/content/" xmlns:atom="http://www.w3.org/2005/Atom" version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:podcast="https://podcastindex.org/namespace/1.0" xmlns:googleplay="http://www.google.com/schemas/play-podcasts/1.0">`)
	b.WriteString("<channel>")
	b.WriteString("<title>" + cdata(title) + "</title>")
	b.WriteString("<description>" + cdata(channelDescription) + "</description>")
	b.WriteString("<link>" + xmlEscape(site) + "</link>")
	b.WriteString("<image><url>" + xmlEscape(image) + "</url><title>" + xmlEscape(title) + "</title><link>" + xmlEscape(site) + "</link></image>")
	b.WriteString("<generator>Audiobookshelf</generator>")
	b.WriteString("<lastBuildDate>" + now.UTC().Format(http.TimeFormat) + "</lastBuildDate>")
	b.WriteString(`<atom:link href="` + xmlEscape(feed) + `" rel="self" type="application/rss+xml"/>`)
	b.WriteString("<language>" + xmlEscape(language) + "</language>")
	// Audiobookshelf names its developer when the books have no author.
	channelAuthor := author
	if channelAuthor == "" {
		channelAuthor = "Silo"
	}
	b.WriteString("<author>" + xmlEscape(channelAuthor) + "</author>")
	b.WriteString("<itunes:author>" + xmlEscape(channelAuthor) + "</itunes:author>")
	b.WriteString("<itunes:type>serial</itunes:type>")
	b.WriteString(`<itunes:image href="` + xmlEscape(image) + `"/>`)
	b.WriteString("<itunes:explicit>" + strconv.FormatBool(src.explicit) + "</itunes:explicit>")
	if description != "" {
		b.WriteString("<itunes:summary>" + cdata(description) + "</itunes:summary>")
	}
	ownerName := author
	if f.OwnerName != nil {
		ownerName = *f.OwnerName
	}
	if ownerName != "" || f.OwnerEmail != nil {
		b.WriteString("<itunes:owner>")
		if ownerName != "" {
			b.WriteString("<itunes:name>" + xmlEscape(ownerName) + "</itunes:name>")
		}
		if f.OwnerEmail != nil {
			b.WriteString("<itunes:email>" + xmlEscape(*f.OwnerEmail) + "</itunes:email>")
		}
		b.WriteString("</itunes:owner>")
	}
	if f.PreventIndexing {
		b.WriteString("<itunes:block>yes</itunes:block><googleplay:block>yes</googleplay:block>")
	}
	for _, ep := range src.episodes(f) {
		enclosure := hostPrefix + ep.url
		b.WriteString("<item>")
		b.WriteString("<title>" + cdata(ep.title) + "</title>")
		if ep.description != "" {
			b.WriteString("<description>" + cdata(ep.description) + "</description>")
		}
		b.WriteString("<link>" + xmlEscape(hostPrefix+ep.link) + "</link>")
		b.WriteString(`<guid isPermaLink="false">` + xmlEscape(enclosure) + "</guid>")
		if ep.author != "" {
			b.WriteString("<dc:creator>" + cdata(ep.author) + "</dc:creator>")
		}
		b.WriteString("<pubDate>" + ep.pubDate + "</pubDate>")
		b.WriteString(`<enclosure url="` + xmlEscape(enclosure) + `" length="` + strconv.FormatInt(ep.size, 10) + `" type="` + xmlEscape(ep.mimeType) + `"/>`)
		if ep.author != "" {
			b.WriteString("<itunes:author>" + xmlEscape(ep.author) + "</itunes:author>")
		}
		b.WriteString("<itunes:duration>" + strconv.FormatInt(int64(math.Round(ep.duration)), 10) + "</itunes:duration>")
		b.WriteString("<itunes:explicit>" + strconv.FormatBool(ep.explicit) + "</itunes:explicit>")
		if ep.description != "" {
			b.WriteString("<itunes:summary>" + cdata(ep.description) + "</itunes:summary>")
		}
		b.WriteString("</item>")
	}
	b.WriteString("</channel></rss>")
	return b.String()
}

// cdata wraps s in a CDATA section, splitting any "]]>" it contains.
func cdata(s string) string {
	return "<![CDATA[" + strings.ReplaceAll(s, "]]>", "]]]]><![CDATA[>") + "]]>"
}

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;")
	return r.Replace(s)
}
