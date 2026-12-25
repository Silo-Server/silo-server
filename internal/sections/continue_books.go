package sections

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// A Continue row lists audiobooks and ebooks, not their books, because the
// position belongs to the edition and the edition is what opens. Each book shows
// once in a row all the same, with the edition of the row's format that the profile
// used last, and with the book's title and cover. A profile that listens to a book
// and reads it finds it in both rows.

var editionTypes = []string{mediaScopeAudiobook, mediaScopeEbook}

// editionBook is the book of an edition on a Continue card.
type editionBook struct {
	Edition, ID string
	Title       string
	// Language, OriginalLanguage and LockedFields decide which translation of the
	// title a card shows.
	Language, OriginalLanguage      string
	LockedFields                    []int
	PosterPath, PosterThumbhash     string
	BackdropPath, BackdropThumbhash string
	// Shown says that the viewer may see the edition that the book's title and
	// cover come from. The card of the edition keeps its own otherwise.
	Shown bool
}

// continueBookCards drops the editions of items whose book the profile used since
// through another edition of the same format, or finished in either format, and
// gives those that stay their book's title and cover: opening the ebook does not end
// a recording, but a book finished as an ebook is not one to go on listening to.
// Other editions count when the viewer may see them in the libraries of the row
// (access, a rowAccess of viewer).
func (f *Fetcher) continueBookCards(ctx context.Context, store userstore.UserStore, userID int, profileID string, items []*models.MediaItem, meta map[string]SectionItemMeta, viewer, access catalog.AccessFilter) ([]*models.MediaItem, error) {
	var ids []string
	for _, item := range items {
		if item.Type == mediaScopeAudiobook || item.Type == mediaScopeEbook {
			ids = append(ids, item.ContentID)
		}
	}
	if len(ids) == 0 || f.pool == nil {
		return items, nil
	}
	books, err := f.booksOfEditions(ctx, ids, viewer)
	if err != nil || len(books) == 0 {
		return items, err
	}
	used, err := f.editionsUsed(ctx, store, userID, profileID, books, access)
	if err != nil {
		return nil, err
	}

	kept := make([]*models.MediaItem, 0, len(items))
	for _, item := range items {
		book, linked := books[item.ContentID]
		if !linked {
			kept = append(kept, item)
			continue
		}
		card := meta[item.ContentID]
		if last := used[bookFormat{book.ID, item.Type}]; last.after(editionUse{item.ContentID, card.SortTimestamp}) {
			continue
		}
		card.WorkID = book.ID
		if book.Shown {
			card.TextID = book.ID
			item.Title, item.DefaultMetadataLanguage, item.OriginalLanguage, item.LockedFields = book.Title, book.Language, book.OriginalLanguage, book.LockedFields
			item.PosterPath, item.PosterThumbhash = book.PosterPath, book.PosterThumbhash
			item.BackdropPath, item.BackdropThumbhash = book.BackdropPath, book.BackdropThumbhash
		}
		meta[item.ContentID] = card
		kept = append(kept, item)
	}
	return kept, nil
}

// booksOfEditions returns the books of the editions among ids, by edition.
func (f *Fetcher) booksOfEditions(ctx context.Context, ids []string, viewer catalog.AccessFilter) (map[string]editionBook, error) {
	conditions := []string{"source.content_id = first.edition_content_id"}
	args := []any{ids}
	argIdx := 2
	catalog.ApplyItemAccess("source", catalog.ItemRead{Listed: true, ByKey: true, Types: editionTypes}, viewer, &conditions, &args, &argIdx)
	rows, err := f.pool.Query(ctx, `
		SELECT be.edition_content_id, book.content_id, book.title, book.default_metadata_language, book.original_language, book.locked_fields, book.poster_path, book.poster_thumbhash, book.backdrop_path, book.backdrop_thumbhash,
		       EXISTS (SELECT 1 FROM media_items source WHERE `+strings.Join(conditions, " AND ")+`)
		FROM book_editions be
		JOIN media_items book ON book.content_id = be.work_content_id
		LEFT JOIN book_editions first ON first.work_content_id = be.work_content_id AND first.shown_order = 1
		WHERE be.edition_content_id = ANY($1::text[])`, args...)
	if err != nil {
		return nil, fmt.Errorf("reading the books of Continue cards: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[editionBook])
	if err != nil {
		return nil, fmt.Errorf("reading the books of Continue cards: %w", err)
	}
	books := make(map[string]editionBook, len(found))
	for _, book := range found {
		books[book.Edition] = book
	}
	return books, nil
}

// editionUse is when a profile last used an edition.
type editionUse struct {
	id string
	at time.Time
}

// after reports whether u is the later use. The ID decides between two at the same
// second, so that one of the two stays.
func (u editionUse) after(other editionUse) bool {
	if u.id == other.id {
		return false
	}
	return u.at.After(other.at) || u.at.Equal(other.at) && u.id > other.id
}

// bookFormat is a book in one of editionTypes.
type bookFormat struct{ bookID, format string }

// editionsUsed returns, for each format of the books, the edition among those that
// access allows which the profile used last. A finished one counts in both formats.
func (f *Fetcher) editionsUsed(ctx context.Context, store userstore.UserStore, userID int, profileID string, books map[string]editionBook, access catalog.AccessFilter) (map[bookFormat]editionUse, error) {
	bookIDs := make([]string, 0, len(books))
	for _, book := range books {
		bookIDs = append(bookIDs, book.ID)
	}
	conditions := []string{"be.work_content_id = ANY($1::text[])"}
	args := []any{bookIDs}
	argIdx := 2
	catalog.ApplyItemAccess("mi", catalog.ItemRead{Listed: true, ByKey: true, Types: editionTypes}, access, &conditions, &args, &argIdx)
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err := f.pool.Query(ctx, `
		SELECT mi.content_id, mi.type, be.work_content_id
		FROM book_editions be JOIN media_items mi ON mi.content_id = be.edition_content_id
		WHERE `+strings.Join(conditions, " AND "), args...)
	if err != nil {
		return nil, fmt.Errorf("listing the editions of Continue cards: %w", err)
	}
	var id, kind, bookID string
	bookOf := map[string]string{}
	var audiobooks, ebooks []string
	if _, err := pgx.ForEachRow(rows, []any{&id, &kind, &bookID}, func() error {
		bookOf[id] = bookID
		if kind == mediaScopeEbook {
			ebooks = append(ebooks, id)
		} else {
			audiobooks = append(audiobooks, id)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("listing the editions of Continue cards: %w", err)
	}

	last := make(map[bookFormat]editionUse, len(books))
	note := func(entry userstore.WatchProgress, format string) {
		at, err := time.Parse(time.RFC3339, entry.UpdatedAt)
		if err != nil || !entry.Completed && entry.PositionSeconds <= 0 {
			return
		}
		use := editionUse{entry.MediaItemID, at}
		for _, row := range editionTypes {
			key := bookFormat{bookOf[entry.MediaItemID], row}
			if (row == format || entry.Completed) && use.after(last[key]) {
				last[key] = use
			}
		}
	}
	if len(audiobooks) > 0 {
		listened, err := userstore.ListProgressWithCompletedHistory(ctx, store, profileID, audiobooks)
		if err != nil {
			return nil, fmt.Errorf("reading the use of audiobooks: %w", err)
		}
		for _, entry := range listened {
			note(entry, mediaScopeAudiobook)
		}
	}
	if len(ebooks) > 0 {
		read, err := f.queryEbookProgress(ctx, ebookProgressOfItemsQuery, userID, profileID, ebooks)
		if err != nil {
			return nil, fmt.Errorf("reading the use of ebooks: %w", err)
		}
		for _, entry := range read {
			note(entry, mediaScopeEbook)
		}
	}
	return last, nil
}
