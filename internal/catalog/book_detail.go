package catalog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/ctxerr"
	"github.com/Silo-Server/silo-server/internal/models"
)

// BookDetailExtension is the part of a book's page that other items do not have.
type BookDetailExtension struct {
	Authors []BookPerson
	// Narrators are those of every edition the viewer may see.
	Narrators []BookPerson
	// SeriesName and SeriesIndex are the book's place in its series, "" and nil
	// without one. Series also lists the other books.
	SeriesName  string
	SeriesIndex *float64
	Series      *AudiobookSeriesGroup
	Related     AudiobookRelatedContent
	// Editions are the ones the viewer may see: audiobooks, then ebooks, each in
	// the book's order.
	Editions []BookEditionDetail
	// shown is the edition the book shows its text and cover from.
	shown string
}

// PlayEdition returns the edition that a button of the book opens (PlayEdition),
// among those in format unless it is "". It is nil when none has a file.
func (b *BookDetailExtension) PlayEdition(format string) *BookEditionDetail {
	return b.playEdition(func(edition *BookEditionDetail) bool {
		return len(edition.Versions) > 0 && (format == "" || edition.Format == format)
	})
}

// Described returns the edition that the card of the book describes: the one its
// play button opens, playID, else what that would be if every edition had a file.
// It is nil when the viewer may see none.
func (b *BookDetailExtension) Described(playID string) *BookEditionDetail {
	if edition := b.edition(playID); edition != nil {
		return edition
	}
	return b.playEdition(func(*BookEditionDetail) bool { return true })
}

func (b *BookDetailExtension) playEdition(among func(*BookEditionDetail) bool) *BookEditionDetail {
	var editions []BookEdition
	lastUse := make(map[string]time.Time)
	for i := range b.Editions {
		if edition := &b.Editions[i]; among(edition) {
			editions = append(editions, BookEdition{ContentID: edition.ContentID, Type: edition.Format})
			if edition.LastUsedAt != nil {
				lastUse[edition.ContentID] = *edition.LastUsedAt
			}
		}
	}
	return b.edition(PlayEdition(editions, b.shown, lastUse))
}

func (b *BookDetailExtension) edition(id string) *BookEditionDetail {
	i := slices.IndexFunc(b.Editions, func(edition BookEditionDetail) bool { return edition.ContentID == id })
	if i < 0 {
		return nil
	}
	return &b.Editions[i]
}

// BookEditionDetail is an audiobook or ebook on the page of its book.
type BookEditionDetail struct {
	ContentID string
	// Format is audiobook or ebook.
	Format string
	// Title is set only when it is not the book's.
	Title string
	// Narrators are an audiobook's.
	Narrators []BookPerson
	// Language is the one the edition is written or read in, as its files name
	// it.
	Language        string
	Publisher       string
	Year            int
	ISBN, ASIN      string
	PosterURL       string
	PosterThumbhash string
	// Versions are the files the viewer may have. An edition stays on the page
	// when there are none.
	Versions []FileVersion
	// Chapters are an audiobook's, across all its files.
	Chapters []BookChapter
	// DurationSeconds is an audiobook's listening time, and PageCount an ebook's
	// length; 0 when no file reports it.
	DurationSeconds, PageCount int
	// Played, ProgressRatio and LastUsedAt are the profile's. ProgressRatio is
	// set while the edition is started and not finished, and PositionSeconds is
	// where the profile is in an audiobook.
	Played          bool
	ProgressRatio   *float64
	PositionSeconds float64
	LastUsedAt      *time.Time
}

// BookChapter is a chapter of an audiobook. Its times count from the start of the
// first file, as the profile's position does.
type BookChapter struct {
	// Title is "" when the file does not name it.
	Title                    string
	StartSeconds, EndSeconds float64
	FileID                   int
}

// booksOfItems returns the book of each audiobook and ebook among items that is
// an edition of one. It is empty for a viewer whose surface has no books.
func (s *DetailService) booksOfItems(ctx context.Context, items []*models.MediaItem, filter AccessFilter) (map[string]string, error) {
	if s.itemRepo == nil || s.itemRepo.pool == nil || slices.Contains(filter.ExcludedMediaTypes, bookItemType) {
		return nil, nil
	}
	var editionIDs []string
	for _, item := range items {
		if slices.Contains(editionItemTypes, item.Type) {
			editionIDs = append(editionIDs, item.ContentID)
		}
	}
	return BooksOfEditions(ctx, s.itemRepo.pool, editionIDs)
}

// attachBook completes the detail of a book: what the viewer may read of its
// credits, and Book. A batch of details leaves Book out. base is the book as it
// is stored, and item has the viewer's language.
func (s *DetailService) attachBook(ctx context.Context, base, item *models.MediaItem, detail *ItemDetail, filter AccessFilter, pf *itemDetailPrefetch) error {
	batched := pf != nil && pf.haveBook
	limited := filter.NarrowsCatalog()
	if s.itemRepo == nil || s.itemRepo.pool == nil || batched && !limited {
		return nil
	}
	found, err := VisibleEditions(ctx, s.itemRepo.pool, []string{item.ContentID}, filter)
	if err != nil {
		return err
	}
	editions := found[item.ContentID]
	if limited {
		if len(editions) == 0 {
			return ErrItemNotFound // Hidden since the viewer's access was checked.
		}
		if err := s.creditVisibleEditions(ctx, item, editions, detail, filter, pf); err != nil {
			return err
		}
	}
	if batched {
		return nil
	}

	book := &BookDetailExtension{
		Authors:   audiobookPeopleFromCrew(detail.Crew, models.PersonKindAuthor.String()),
		Narrators: audiobookPeopleFromCrew(detail.Crew, models.PersonKindNarrator.String()),
	}
	if book.Editions, err = s.bookEditionDetails(ctx, base, item, editions, filter); err != nil {
		return err
	}
	if book.shown, err = s.editionShown(ctx, item); err != nil {
		return err
	}
	related := s.relatedBooks(ctx, base, "", filter)
	book.SeriesName, book.SeriesIndex = related.seriesName, related.seriesIndex
	book.Series, book.Related = related.series, related.content()
	detail.Book = book
	return nil
}

// editionShown returns the edition that a book shows its text and cover from.
func (s *DetailService) editionShown(ctx context.Context, item *models.MediaItem) (string, error) {
	if item.TextFrom != "" {
		return item.TextFrom, nil
	}
	var source string
	err := s.itemRepo.pool.QueryRow(ctx, `SELECT COALESCE(source_edition_id, '') FROM book_works WHERE work_content_id = $1`, item.ContentID).Scan(&source)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("reading the edition a book shows: %w", err)
	}
	return source, nil
}

// creditVisibleEditions leaves in the credits of a book the authors of the
// edition whose text it shows and the narrators of the editions the viewer may
// see. A book's row credits all its editions. Credits an admin locked stay.
func (s *DetailService) creditVisibleEditions(ctx context.Context, item *models.MediaItem, editions []BookEdition, detail *ItemDetail, filter AccessFilter, pf *itemDetailPrefetch) error {
	if s.personRepo == nil || pf != nil && pf.skipCredits || creditsLocked(item) {
		return nil
	}
	ids := make([]string, len(editions))
	for i, edition := range editions {
		ids[i] = edition.ContentID
	}
	credits, err := s.personRepo.ListForItems(ctx, ids)
	if err != nil {
		return err
	}
	narrators := make(map[int64]bool)
	for _, people := range credits {
		for _, person := range people {
			narrators[person.ID] = narrators[person.ID] || person.Kind == models.PersonKindNarrator
		}
	}
	crew := make([]CrewCredit, 0, len(detail.Crew))
	if item.TextFrom != "" {
		_, authors := splitCastCrew(s.personCredits(ctx, slices.DeleteFunc(credits[item.TextFrom], func(person models.ItemPerson) bool {
			return person.Kind != models.PersonKindAuthor
		}), filter))
		crew = append(crew, authors...)
	}
	for _, credit := range detail.Crew {
		switch credit.Job {
		case models.PersonKindAuthor.String():
			if item.TextFrom != "" {
				continue
			}
		case models.PersonKindNarrator.String():
			if id, err := strconv.ParseInt(credit.PersonID, 10, 64); err != nil || !narrators[id] {
				continue
			}
		}
		crew = append(crew, credit)
	}
	detail.Crew = crew
	return nil
}

// creditsLocked reports whether an admin set the credits of a book. The locks of
// the cast and of the crew each cover them, as on an edition.
func creditsLocked(book *models.MediaItem) bool {
	return slices.Contains(book.LockedFields, fieldCastLocked) || slices.Contains(book.LockedFields, fieldCrewLocked)
}

// authorsID and seriesID are the items whose authors and series a book shows:
// the edition its text is from, unless an admin set them on the book.
func authorsID(item *models.MediaItem) string {
	if creditsLocked(item) {
		return item.ContentID
	}
	return textID(item)
}

func seriesID(item *models.MediaItem) string {
	if slices.Contains(item.LockedFields, fieldSeriesLocked) {
		return item.ContentID
	}
	return textID(item)
}

// bookEditionDetails describes the editions of a book, audiobooks first. Each is
// read as its own page reads it.
func (s *DetailService) bookEditionDetails(ctx context.Context, base, item *models.MediaItem, editions []BookEdition, filter AccessFilter) ([]BookEditionDetail, error) {
	result := make([]BookEditionDetail, 0, len(editions))
	if len(editions) == 0 {
		return result, nil
	}
	ids := make([]string, len(editions))
	for i, edition := range editions {
		ids[i] = edition.ContentID
	}
	// A book opened from one library also lists its editions in the others,
	// unless files are kept to the library too.
	read := filter
	if !filter.ScopeFilesToLibrary {
		read = filter.WithoutPresentationLibrary()
	}
	details, err := s.GetItemDetailsByIDsWithOptions(ctx, ids, read, ItemDetailBatchOptions{
		SkipFolderPaths: true, SkipSubtitleDefaults: true, SkipPlaybackPreviews: true, SkipRatingSources: true, skipRelatedBooks: true,
	})
	if err != nil {
		return nil, fmt.Errorf("reading the editions of a book: %w", err)
	}
	identifiers, err := s.bookIdentifiers(ctx, ids)
	if err != nil {
		return nil, err
	}
	states := s.viewerEditionStates(ctx, editions, filter)
	for _, edition := range editions {
		d := details[edition.ContentID]
		if d == nil {
			continue
		}
		out := BookEditionDetail{
			ContentID:       edition.ContentID,
			Format:          edition.Type,
			Language:        d.OriginalLanguage,
			Publisher:       firstNonEmptyString(d.Studios),
			Year:            d.Year,
			ISBN:            identifiers[edition.ContentID]["isbn"],
			ASIN:            identifiers[edition.ContentID]["asin"],
			PosterURL:       d.PosterURL,
			PosterThumbhash: d.PosterThumbhash,
			Versions:        d.Versions,
		}
		// Only the book is translated, so an edition can still have the title that
		// the book had before.
		if d.Title != item.Title && d.Title != base.Title {
			out.Title = d.Title
		}
		if edition.Type == detailTypeAudiobook {
			out.Narrators = audiobookPeopleFromCrew(d.Crew, models.PersonKindNarrator.String())
			out.DurationSeconds = totalVersionDuration(d.Versions)
			out.Chapters = bookChapters(d.Versions)
		} else {
			// The files of an ebook are formats of one text, and their duration is
			// their page count.
			for _, version := range d.Versions {
				out.PageCount = max(out.PageCount, version.Duration)
			}
		}
		if state, used := states[edition.ContentID]; used {
			out.Played, out.ProgressRatio = state.finished, state.ratio()
			if edition.Type == detailTypeAudiobook {
				out.PositionSeconds = state.position
			}
			if !state.usedAt.IsZero() {
				out.LastUsedAt = &state.usedAt
			}
		}
		result = append(result, out)
	}
	slices.SortStableFunc(result, func(a, b BookEditionDetail) int {
		return slices.Index(editionItemTypes, a.Format) - slices.Index(editionItemTypes, b.Format)
	})
	return result, nil
}

// bookChapters puts the chapters of an audiobook's files on one timeline, each
// file after those before it. A chapter without an end lasts until the next one,
// or the end of its file.
func bookChapters(files []FileVersion) []BookChapter {
	var chapters []BookChapter
	begin := 0.0
	for _, file := range files {
		for i, chapter := range file.Chapters {
			end := chapter.EndSeconds
			if end <= chapter.StartSeconds {
				end = float64(file.Duration)
				if i+1 < len(file.Chapters) {
					end = file.Chapters[i+1].StartSeconds
				}
			}
			chapters = append(chapters, BookChapter{
				Title: strings.TrimSpace(chapter.Title), FileID: file.FileID,
				StartSeconds: begin + chapter.StartSeconds, EndSeconds: begin + max(end, chapter.StartSeconds),
			})
		}
		begin += float64(max(file.Duration, 0))
	}
	return chapters
}

// bookIdentifiers returns the ISBN and ASIN of each edition in ids, by provider
// name.
func (s *DetailService) bookIdentifiers(ctx context.Context, ids []string) (map[string]map[string]string, error) {
	rows, err := s.itemRepo.pool.Query(ctx, `
		SELECT content_id, provider, provider_id FROM media_item_provider_ids
		WHERE content_id = ANY($1::text[]) AND provider IN ('isbn', 'asin')`, ids)
	if err != nil {
		return nil, fmt.Errorf("reading the identifiers of editions: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ ContentID, Provider, ID string }])
	if err != nil {
		return nil, fmt.Errorf("reading the identifiers of editions: %w", err)
	}
	identifiers := make(map[string]map[string]string, len(ids))
	for _, row := range found {
		if identifiers[row.ContentID] == nil {
			identifiers[row.ContentID] = make(map[string]string, 2)
		}
		identifiers[row.ContentID][row.Provider] = strings.TrimSpace(row.ID)
	}
	return identifiers, nil
}

// viewerEditionStates is editionStates for the profile of filter, for pages that
// only decorate their books with it: a failed read leaves them unset.
func (s *DetailService) viewerEditionStates(ctx context.Context, editions []BookEdition, filter AccessFilter) map[string]editionState {
	if len(editions) == 0 || filter.UserID == 0 || filter.ProfileID == "" || s.itemRepo == nil {
		return nil
	}
	var store PlayableTargetProgressStore
	if s.userStoreProvider != nil {
		userStore, err := s.userStoreProvider.ForUser(ctx, filter.UserID)
		if err != nil {
			slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "books shown without progress", "component", "catalog", "error", err)
			return nil
		}
		if userStore != nil {
			store = userStore
		}
	}
	states, err := editionStates(ctx, s.itemRepo.pool, store, filter.UserID, filter.ProfileID, editions)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "books shown without progress", "component", "catalog", "error", err)
		return nil
	}
	return states
}

// bookState is what the profile did with a book: finished when it finished an
// edition, also one it may not see, and else as far as it is into the one that it
// used last among those it may see.
func bookState(editions []viewerEdition, states map[string]editionState) (played bool, ratio *float64) {
	var last editionState
	for _, edition := range editions {
		state, used := states[edition.ContentID]
		if state.finished {
			return true, nil
		}
		if used && edition.visible && (last == editionState{} || state.usedAt.After(last.usedAt)) {
			last = state
		}
	}
	return false, last.ratio()
}
