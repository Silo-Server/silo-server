package catalog

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// VisibleEditions is EditionsOfBooks for a viewer: only the editions they may
// see, and only the books that have one.
func VisibleEditions(ctx context.Context, q rowQuerier, bookIDs []string, filter AccessFilter) (map[string][]BookEdition, error) {
	all, err := editionsForViewer(ctx, q, bookIDs, filter)
	if err != nil {
		return nil, err
	}
	editions := make(map[string][]BookEdition, len(all))
	for book, of := range all {
		for _, edition := range of {
			if edition.visible {
				editions[book] = append(editions[book], edition.BookEdition)
			}
		}
	}
	return editions, nil
}

// viewerEdition is an edition of a book. One the viewer may not see still counts
// for whether they finished the book, and for nothing else.
type viewerEdition struct {
	BookEdition
	visible bool
}

// editionsForViewer is EditionsOfBooks with which editions the viewer may see.
func editionsForViewer(ctx context.Context, q rowQuerier, bookIDs []string, filter AccessFilter) (map[string][]viewerEdition, error) {
	if len(bookIDs) == 0 {
		return nil, nil
	}
	args := []any{bookIDs}
	argIdx := 2
	rows, err := q.Query(ctx, `
		SELECT be.work_content_id, be.edition_content_id, edition.type, (`+editionConditions(filter, false, &args, &argIdx)+`) IS TRUE
		FROM book_editions be
		JOIN media_items edition ON edition.content_id = be.edition_content_id
		WHERE be.work_content_id = ANY($1::text[])
		ORDER BY be.work_content_id, be.created_at, be.edition_content_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("reading the editions of books: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
		Book, ContentID, Type string
		Visible               bool
	}])
	if err != nil {
		return nil, fmt.Errorf("reading the editions of books: %w", err)
	}
	editions := make(map[string][]viewerEdition)
	for _, edition := range found {
		editions[edition.Book] = append(editions[edition.Book], viewerEdition{BookEdition{ContentID: edition.ContentID, Type: edition.Type}, edition.Visible})
	}
	return editions, nil
}

// playableEditionSQL holds for an edition be with a file that is there and that
// the viewer may play, in one of libraryIDs if there are any.
func playableEditionSQL(filter AccessFilter, libraryIDs []int, args *[]any, argIdx *int) string {
	bind := func(value any) int {
		*args = append(*args, value)
		*argIdx++
		return *argIdx - 1
	}
	conditions := append([]string{"mf.content_id = be.edition_content_id", playableFileExists}, mediaFileAccessConditions("mf", filter, bind)...)
	if len(libraryIDs) > 0 {
		conditions = append(conditions, fmt.Sprintf("mf.media_folder_id = ANY($%d)", bind(libraryIDs)))
	}
	return `EXISTS (SELECT 1 FROM media_files mf JOIN media_folders pf ON pf.id = mf.media_folder_id AND pf.enabled
			WHERE ` + strings.Join(conditions, " AND ") + `)`
}

// PlayableEditions returns which editions of each of bookIDs have a file that is
// there and that filter's viewer may play.
func PlayableEditions(ctx context.Context, q rowQuerier, bookIDs []string, filter AccessFilter) (map[string][]string, error) {
	args := []any{bookIDs}
	argIdx := 2
	rows, err := q.Query(ctx, `
		SELECT be.work_content_id, be.edition_content_id FROM book_editions be
		WHERE be.work_content_id = ANY($1::text[]) AND `+playableEditionSQL(filter, nil, &args, &argIdx), args...)
	if err != nil {
		return nil, fmt.Errorf("reading which editions have a file: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ Book, Edition string }])
	if err != nil {
		return nil, fmt.Errorf("reading which editions have a file: %w", err)
	}
	playable := make(map[string][]string, len(bookIDs))
	for _, edition := range found {
		playable[edition.Book] = append(playable[edition.Book], edition.Edition)
	}
	return playable, nil
}

// PlayEdition returns the edition that the play button of a book opens: the one
// the profile used last, else an audiobook before an ebook. Among several of
// that format it is the one the book shows its text and cover from, else the
// first. editions are those the viewer may see, with a file they may have, in
// the book's order; "" when there are none. lastUse holds the editions the
// profile ever used.
func PlayEdition(editions []BookEdition, shown string, lastUse map[string]time.Time) string {
	last := ""
	for _, edition := range editions {
		if used, ok := lastUse[edition.ContentID]; ok && (last == "" || used.After(lastUse[last])) {
			last = edition.ContentID
		}
	}
	if last != "" {
		return last
	}
	isAudiobook := func(edition BookEdition) bool { return edition.Type == detailTypeAudiobook }
	if slices.ContainsFunc(editions, isAudiobook) {
		editions = slices.DeleteFunc(slices.Clone(editions), func(edition BookEdition) bool { return !isAudiobook(edition) })
	}
	if slices.ContainsFunc(editions, func(edition BookEdition) bool { return edition.ContentID == shown }) {
		return shown
	}
	if len(editions) > 0 {
		return editions[0].ContentID
	}
	return ""
}

// editionState is what a profile did with an edition.
type editionState struct {
	finished bool
	// position is where the profile is, out of duration: seconds of an audiobook,
	// and the part read of an ebook, whose duration is 1.
	position, duration float64
	usedAt             time.Time
}

// ratio is how far the profile is into the edition, nil unless it is part way.
func (s editionState) ratio() *float64 {
	if s.finished || s.position <= 0 || s.duration <= 0 {
		return nil
	}
	return new(min(s.position/s.duration, 1))
}

// editionStates reads what the profile did with audiobooks and ebooks, as a
// catalog card reads it: a visible finished play counts as finished, and what the
// profile hid from its history does not count. Editions it never used are left
// out. Without a store that knows finished plays, only progress counts.
func editionStates(ctx context.Context, pool *pgxpool.Pool, store PlayableTargetProgressStore, userID int, profileID string, editions []BookEdition) (map[string]editionState, error) {
	var audiobooks, ebooks []string
	for _, edition := range editions {
		if edition.Type == detailTypeEbook {
			ebooks = append(ebooks, edition.ContentID)
		} else {
			audiobooks = append(audiobooks, edition.ContentID)
		}
	}
	states := make(map[string]editionState, len(editions))
	if len(audiobooks) > 0 && store != nil {
		listened, err := audiobookProgress(ctx, store, profileID, audiobooks)
		if err != nil {
			return nil, fmt.Errorf("reading the progress of audiobooks: %w", err)
		}
		for id, p := range listened {
			usedAt, _ := time.Parse(time.RFC3339, p.UpdatedAt)
			states[id] = editionState{finished: p.Completed, position: p.PositionSeconds, duration: p.DurationSeconds, usedAt: usedAt}
		}
	}
	if len(ebooks) == 0 || pool == nil {
		return states, nil
	}
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err := pool.Query(ctx, `
		SELECT erp.content_id, erp.progress::float8, erp.updated_at
		FROM ebook_reader_progress erp
		WHERE erp.user_id = $1 AND erp.profile_id = $2 AND erp.content_id = ANY($3::text[])
		  AND erp.progress > 0
		  AND `+notHiddenProgressSQL("erp", "content_id"), userID, profileID, ebooks)
	if err != nil {
		return nil, fmt.Errorf("reading the progress of ebooks: %w", err)
	}
	var id string
	var progress float64
	var usedAt time.Time
	if _, err := pgx.ForEachRow(rows, []any{&id, &progress, &usedAt}, func() error {
		states[id] = editionState{finished: progress >= models.EbookFinishedProgressThreshold, position: progress, duration: 1, usedAt: usedAt}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("reading the progress of ebooks: %w", err)
	}
	return states, nil
}

func audiobookProgress(ctx context.Context, store PlayableTargetProgressStore, profileID string, ids []string) (map[string]userstore.WatchProgress, error) {
	if full, ok := store.(userstore.ProgressCompletionStore); ok {
		return userstore.ListProgressWithCompletedHistory(ctx, full, profileID, ids)
	}
	return store.ListProgressByMediaItems(ctx, profileID, ids)
}

// lastUses is when the profile last used each of the editions in states.
func lastUses(states map[string]editionState) map[string]time.Time {
	uses := make(map[string]time.Time, len(states))
	for id, state := range states {
		uses[id] = state.usedAt
	}
	return uses
}

// resolveBooks resolves the books among the cards of q: the edition each one's
// play button opens, among those with a file the profile may play in the card's
// libraries.
func (r *PlayableTargetResolver) resolveBooks(ctx context.Context, q PlayableTargetQuery, result map[string]PlayableTarget) error {
	var ids []string
	for _, item := range q.Items {
		if strings.EqualFold(strings.TrimSpace(item.Type), bookItemType) {
			ids = append(ids, strings.TrimSpace(item.ContentID))
		}
	}
	if len(ids) == 0 {
		return nil
	}
	args := []any{ids}
	argIdx := 2
	conditions := editionConditions(q.Access, false, &args, &argIdx) + " AND " + playableEditionSQL(q.Access, q.LibraryIDs, &args, &argIdx)
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err := r.pool.Query(ctx, `
		SELECT be.work_content_id, be.edition_content_id, edition.type, COALESCE(bw.source_edition_id, '')
		FROM book_editions be
		JOIN media_items edition ON edition.content_id = be.edition_content_id
		LEFT JOIN book_works bw ON bw.work_content_id = be.work_content_id
		WHERE be.work_content_id = ANY($1::text[])
		  AND `+conditions+`
		ORDER BY be.work_content_id, be.created_at, be.edition_content_id`, args...)
	if err != nil {
		return fmt.Errorf("resolving the playable editions of books: %w", err)
	}
	playable := make(map[string][]BookEdition, len(ids))
	shown := make(map[string]string, len(ids))
	var editions []BookEdition
	var book, source string
	var edition BookEdition
	if _, err := pgx.ForEachRow(rows, []any{&book, &edition.ContentID, &edition.Type, &source}, func() error {
		playable[book] = append(playable[book], edition)
		shown[book] = source
		editions = append(editions, edition)
		return nil
	}); err != nil {
		return fmt.Errorf("resolving the playable editions of books: %w", err)
	}
	instead, err := editionsShownInstead(ctx, r.pool, ids, q.Access)
	if err != nil {
		return err
	}
	maps.Copy(shown, instead)
	states, err := editionStates(ctx, r.pool, q.ProgressStore, q.UserID, q.ProfileID, editions)
	if err != nil {
		return err
	}
	uses := lastUses(states)
	for _, item := range q.Items {
		id := strings.TrimSpace(item.ContentID)
		if !strings.EqualFold(strings.TrimSpace(item.Type), bookItemType) || len(playable[id]) == 0 {
			continue
		}
		play := strings.TrimSpace(item.PreferredContentID)
		if !slices.ContainsFunc(playable[id], func(edition BookEdition) bool { return edition.ContentID == play }) {
			play = PlayEdition(playable[id], shown[id], uses)
		}
		result[item.Key()] = PlayableTarget{ContentID: play}
	}
	return nil
}
