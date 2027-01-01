package audiobooks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/catalog"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/imageutil"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/netguard"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/scanqueue"
	"github.com/Silo-Server/silo-server/internal/scantrigger"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/titleutil"
)

// Timeouts of the editor's outside work.
const (
	editImageFetchTimeout = 30 * time.Second
	editProbeTimeout      = 2 * time.Minute
	// editScanWait bounds how long an item scan waits for the scan queue.
	editScanWait = 15 * time.Minute
	// editScanPoll is how often an item scan reads its scan run.
	editScanPoll = 500 * time.Millisecond
)

// ABSCatalogEditor saves the Audiobookshelf API's catalog edits through
// Silo's metadata write path. Every field an edit changes takes its admin
// lock, so the scanner and the enricher keep it; see
// docs/architecture/audiobook-metadata.md. Nothing is written to media files.
type ABSCatalogEditor struct {
	Pool   *pgxpool.Pool
	Items  *catalog.ItemRepository
	People *catalog.PersonRepository
	// Detail publishes a cover and reclaims an unpublished one.
	Detail *catalog.DetailService
	// Images caches covers and author photos; nil refuses them.
	Images metadata.ImageByteCacher
	// Enricher runs a book's provider step; nil refuses matches.
	Enricher *Enricher
	// Scans queues and reads item scans; nil refuses them.
	Scans *scanqueue.Repository
	// FFprobePath is the ffprobe binary for the probe route.
	FFprobePath func() string
	// EventBus tells every server an item changed; may be nil.
	EventBus cache.EventBus
	// Events publishes realtime catalog.item.changed notifications; may be nil.
	Events *evt.Hub
	// Client fetches images by URL; nil uses a shared guarded default.
	Client *http.Client
}

var (
	defaultEditImageClientOnce sync.Once
	defaultEditImageClient     *http.Client
)

func sharedEditImageClient() *http.Client {
	defaultEditImageClientOnce.Do(func() {
		defaultEditImageClient = netguard.NewClient(editImageFetchTimeout)
	})
	return defaultEditImageClient
}

var _ abs.CatalogEditor = (*ABSCatalogEditor)(nil)

// The field locks an edit takes (metadata.MetadataField).
var (
	lockTitle    = int(metadata.FieldName)
	lockOverview = int(metadata.FieldOverview)
	lockGenres   = int(metadata.FieldGenres)
	lockStudios  = int(metadata.FieldStudios)
	lockCrew     = int(metadata.FieldCrew)
	lockDates    = int(metadata.FieldReleaseDates)
	lockSeries   = int(metadata.FieldSeries)
	lockLanguage = int(metadata.FieldLanguage)
)

// lockFieldsSQL adds the locks in $2 to the items in $1 and stamps them
// changed.
const lockFieldsSQL = `
	UPDATE media_items
	SET locked_fields = ARRAY(
	        SELECT DISTINCT f FROM unnest(COALESCE(locked_fields, '{}'::integer[]) || $2::integer[]) AS f ORDER BY f),
	    updated_at = NOW()
	WHERE content_id = ANY($1)`

// UpdateBook implements abs.CatalogEditor.
func (e *ABSCatalogEditor) UpdateBook(ctx context.Context, contentID string, edit abs.BookEdit) error {
	// A person nobody is credited with is harmless, so names resolve before
	// the item's row lock, as the scanner does.
	var authors, narrators []models.ItemPerson
	var err error
	if edit.Authors != nil {
		if authors, err = e.credits(ctx, contentID, *edit.Authors, models.PersonKindAuthor); err != nil {
			return err
		}
	}
	if edit.Narrators != nil {
		if narrators, err = e.credits(ctx, contentID, *edit.Narrators, models.PersonKindNarrator); err != nil {
			return err
		}
	}
	err = pgx.BeginFunc(ctx, e.Pool, func(tx pgx.Tx) error {
		var sortTitle string
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(sort_title, '') FROM media_items
			WHERE content_id = $1 AND type = $2 FOR UPDATE`, contentID, audiobookItemType).Scan(&sortTitle); err != nil {
			return fmt.Errorf("lock audiobook %s: %w", contentID, err)
		}
		upd, locks := bookMetadataUpdate(edit, sortTitle)
		if err := e.Items.UpdateMetadataTx(ctx, tx, contentID, upd); err != nil {
			return err
		}
		if edit.Language != nil {
			if _, err := tx.Exec(ctx, `UPDATE media_items SET original_language = $2 WHERE content_id = $1`, contentID, strings.TrimSpace(*edit.Language)); err != nil {
				return fmt.Errorf("update audiobook language: %w", err)
			}
		}
		if edit.Authors != nil {
			if err := e.Items.ReplacePeopleKindsTx(ctx, tx, contentID, []models.PersonKind{models.PersonKindAuthor}, authors); err != nil {
				return err
			}
		}
		if edit.Narrators != nil {
			if err := e.Items.ReplacePeopleKindsTx(ctx, tx, contentID, []models.PersonKind{models.PersonKindNarrator}, narrators); err != nil {
				return err
			}
		}
		if edit.Series != nil {
			if err := writeBookSeries(ctx, tx, contentID, *edit.Series); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, lockFieldsSQL, []string{contentID}, locks); err != nil {
			return fmt.Errorf("lock edited audiobook fields: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	e.changed(ctx, contentID)
	return nil
}

// bookMetadataUpdate is the media_items part of an edit and the locks it
// takes. A new title derives the sort title again unless the stored one is
// someone's own.
func bookMetadataUpdate(edit abs.BookEdit, sortTitle string) (*catalog.MetadataUpdate, []int) {
	upd := &catalog.MetadataUpdate{}
	var locks []int
	if edit.Title != nil {
		upd.Title = edit.Title
		if sortTitle == "" || titleutil.IsDefaultSortTitle(sortTitle) {
			derived := titleutil.DeriveDefaultSortTitle(*edit.Title)
			upd.SortTitle = &derived
		}
		locks = append(locks, lockTitle)
	}
	// The subtitle is the tagline, which shares the overview lock.
	if edit.Subtitle != nil {
		upd.Tagline = edit.Subtitle
		locks = append(locks, lockOverview)
	}
	if edit.Description != nil {
		upd.Overview = edit.Description
		locks = append(locks, lockOverview)
	}
	if edit.Publisher != nil {
		studios := []string{}
		if p := strings.TrimSpace(*edit.Publisher); p != "" {
			studios = []string{p}
		}
		upd.Studios = &studios
		locks = append(locks, lockStudios)
	}
	if edit.Genres != nil {
		upd.Genres = edit.Genres
		locks = append(locks, lockGenres)
	}
	if edit.PublishedYear != nil {
		upd.Year = edit.PublishedYear
		locks = append(locks, lockDates)
	}
	if edit.PublishedDate != nil {
		if *edit.PublishedDate == "" {
			upd.Clear = append(upd.Clear, "release_date")
		} else {
			upd.ReleaseDate = edit.PublishedDate
		}
		locks = append(locks, lockDates)
	}
	if edit.Authors != nil || edit.Narrators != nil {
		locks = append(locks, lockCrew)
	}
	if edit.Series != nil {
		locks = append(locks, lockSeries)
	}
	if edit.Language != nil {
		locks = append(locks, lockLanguage)
	}
	slices.Sort(locks)
	return upd, slices.Compact(locks)
}

// credits resolves names to the people credited as kind: the person the
// book already credits under a name, else the one the name finds or makes.
func (e *ABSCatalogEditor) credits(ctx context.Context, contentID string, names []string, kind models.PersonKind) ([]models.ItemPerson, error) {
	current, err := e.Items.GetPeople(ctx, contentID)
	if err != nil {
		return nil, fmt.Errorf("load audiobook credits: %w", err)
	}
	out := make([]models.ItemPerson, 0, len(names))
	for i, name := range names {
		var id int64
		for _, p := range current {
			if p.Kind == kind && strings.EqualFold(p.Name, name) {
				id = p.ID
				break
			}
		}
		if id == 0 {
			if id, err = e.People.FindOrCreate(ctx, models.Person{Name: name}); err != nil {
				return nil, fmt.Errorf("find-or-create person %q: %w", name, err)
			}
		}
		out = append(out, models.ItemPerson{Person: models.Person{ID: id}, Kind: kind, SortOrder: i})
	}
	return out, nil
}

// writeBookSeries stores the book's series: the first of series, or none.
func writeBookSeries(ctx context.Context, tx pgx.Tx, contentID string, series []abs.SeriesEdit) error {
	if len(series) == 0 {
		if _, err := tx.Exec(ctx, `DELETE FROM audiobook_series WHERE content_id = $1`, contentID); err != nil {
			return fmt.Errorf("clear audiobook series: %w", err)
		}
		return nil
	}
	var index any
	if series[0].Sequence != nil {
		index = *series[0].Sequence
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO audiobook_series (content_id, series_name, series_index, updated_at)
		VALUES ($1, $2, $3, NOW())
		ON CONFLICT (content_id) DO UPDATE SET
			series_name = EXCLUDED.series_name, series_index = EXCLUDED.series_index, updated_at = NOW()
	`, contentID, series[0].Name, index); err != nil {
		return fmt.Errorf("store audiobook series: %w", err)
	}
	return nil
}

// SetChapters implements abs.CatalogEditor.
func (e *ABSCatalogEditor) SetChapters(ctx context.Context, contentID string, chapters []abs.ChapterABS) error {
	list := make([]models.MediaChapter, 0, len(chapters))
	for i, c := range chapters {
		list = append(list, models.MediaChapter{Index: i, Title: c.Title, StartSeconds: c.Start, EndSeconds: c.End, Source: catalog.AudiobookChapterSourceAdmin})
	}
	err := pgx.BeginFunc(ctx, e.Pool, func(tx pgx.Tx) error {
		if err := catalog.SetAudiobookChapterOverride(ctx, tx, contentID, list); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE media_items SET updated_at = NOW() WHERE content_id = $1`, contentID)
		return err
	})
	if err != nil {
		return err
	}
	e.changed(ctx, contentID)
	return nil
}

// imageSource is where an image came from: source when given, else the
// upload:// name of its bytes the admin image upload records.
func imageSource(image []byte, source string) string {
	if source != "" {
		return source
	}
	digest := sha256.Sum256(image)
	return "upload://sha256:" + hex.EncodeToString(digest[:])
}

// cacheImage stores image bytes as artwork under contentType/contentID.
func (e *ABSCatalogEditor) cacheImage(ctx context.Context, image []byte, source, contentType, contentID string, imageType metadata.ImageType) (*metadata.CacheImageResult, error) {
	if e.Images == nil {
		return nil, errors.New("artwork storage is not configured")
	}
	digest := sha256.Sum256(image)
	res, err := e.Images.CacheImageBytes(ctx, image, metadata.CacheImageRequest{
		SourceURL:        source,
		ProviderID:       "local",
		ContentType:      contentType,
		ContentID:        contentID,
		ImageType:        imageType,
		KeyDiscriminator: hex.EncodeToString(digest[:4]),
	})
	if err != nil {
		if imageutil.SourceUnusable(err, image) {
			return nil, fmt.Errorf("%w: %w", abs.ErrImageUnusable, err)
		}
		return nil, fmt.Errorf("cache image: %w", err)
	}
	if res == nil || metadata.CachedImageOriginalPath(res) == "" {
		return nil, errors.New("image cache returned no path")
	}
	return res, nil
}

// SetCover implements abs.CatalogEditor. The cover is published with the
// poster lock, like an admin's image upload.
func (e *ABSCatalogEditor) SetCover(ctx context.Context, contentID string, image []byte, source string) error {
	if e.Detail == nil {
		return errors.New("artwork publication is not configured")
	}
	source = imageSource(image, source)
	res, err := e.cacheImage(ctx, image, source, "audiobooks", contentID, metadata.ImagePoster)
	if err != nil {
		return err
	}
	stored := metadata.CachedImageOriginalPath(res)
	if err := e.Detail.PublishArtworkSelection(ctx, catalog.ArtworkSelection{
		TargetType:      audiobookItemType,
		TargetContentID: contentID,
		ImageType:       "poster",
		StoredPath:      stored,
		SourcePath:      source,
		Thumbhash:       res.Thumbhash,
	}); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if gcErr := e.Detail.QueueArtworkRevisionGC(cleanupCtx, stored, "poster", time.Now().Add(time.Hour)); gcErr != nil {
			slog.ErrorContext(ctx, "abs cover: failed to queue unpublished cover cleanup", "component", "audiobooks", "content_id", contentID, "error", gcErr)
		}
		return fmt.Errorf("publish cover: %w", err)
	}
	e.changed(ctx, contentID)
	return nil
}

// FetchImage implements abs.CatalogEditor. Only acting admins reach it, so
// like the admin image picker it may fetch from the server's own network;
// netguard still refuses blocked addresses.
func (e *ABSCatalogEditor) FetchImage(ctx context.Context, rawURL string) ([]byte, error) {
	if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		return nil, fetchError("Invalid URL")
	}
	client := e.Client
	if client == nil {
		client = sharedEditImageClient()
	}
	req, err := http.NewRequestWithContext(netguard.WithPrivateAccess(ctx), http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fetchError("Invalid URL")
	}
	resp, err := client.Do(req)
	if err != nil {
		slog.WarnContext(ctx, "abs edit: image fetch failed", "component", "audiobooks", "error", err)
		return nil, fetchError("Request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fetchError("Request failed with status code " + strconv.Itoa(resp.StatusCode))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxEditImage+1))
	if err != nil {
		return nil, fetchError("Request failed")
	}
	if len(data) > maxEditImage {
		return nil, fetchError("Image is too large")
	}
	return data, nil
}

// fetchError is a failed image fetch, worded as Audiobookshelf's HTTP client
// words it, since the author image route answers with the text.
type fetchError string

func (e fetchError) Error() string { return string(e) }

// maxEditImage caps a fetched image, as the admin image upload does.
const maxEditImage = metadata.MaxUploadedImageBytes

// MatchBook implements abs.CatalogEditor with the enricher's admin refresh
// step. A book that ends without a provider match, or a matched one whose
// record no provider returns, is abs.ErrNoMatch.
func (e *ABSCatalogEditor) MatchBook(ctx context.Context, contentID string) error {
	if e.Enricher == nil {
		return errors.New("audiobook enrichment is not configured")
	}
	if err := e.Enricher.RefreshItem(ctx, contentID); err != nil {
		if errors.Is(err, errMatchedRecordUnavailable) {
			return abs.ErrNoMatch
		}
		return err
	}
	var matched bool
	if err := e.Pool.QueryRow(ctx, `SELECT `+catalog.AudiobookProviderMatchedWhere("$1"), contentID).Scan(&matched); err != nil {
		return fmt.Errorf("read audiobook match: %w", err)
	}
	if !matched {
		return abs.ErrNoMatch
	}
	e.changed(ctx, contentID)
	return nil
}

// ScanBook implements abs.CatalogEditor: it queues a scan of the book's root
// as an admin's path scan, which any server's scan workers run, and waits
// for its run to end. A run of the same root already queued or running
// stands in for it.
func (e *ABSCatalogEditor) ScanBook(ctx context.Context, libraryID int, root string) (abs.ScanOutcome, error) {
	if e.Scans == nil {
		return "", errors.New("scan queue is not configured")
	}
	run, _, err := e.Scans.Create(ctx, scanqueue.CreateInput{
		LibraryID: libraryID,
		Mode:      scanqueue.ModeSubtree,
		Path:      root,
		Trigger:   scantrigger.TriggerLibraryIDPath,
	})
	if err != nil {
		return "", fmt.Errorf("queue book scan: %w", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, editScanWait)
	defer cancel()
	ticker := time.NewTicker(editScanPoll)
	defer ticker.Stop()
	for {
		switch run.Status {
		case scanqueue.StatusCompleted:
			return scanOutcome(run), nil
		case scanqueue.StatusFailed, scanqueue.StatusCancelled:
			return "", fmt.Errorf("book scan %s %s: %s", run.ID, run.Status, run.ErrorMessage)
		}
		select {
		case <-waitCtx.Done():
			return "", fmt.Errorf("book scan %s: %w", run.ID, waitCtx.Err())
		case <-ticker.C:
		}
		if run, err = e.Scans.GetByID(waitCtx, run.ID); err != nil {
			return "", fmt.Errorf("read book scan: %w", err)
		}
	}
}

// scanOutcome reads a finished scan run as Audiobookshelf's ScanResult: a
// root whose every file went missing was removed, one with any new, changed
// or missing file was updated, and the rest is up to date.
func scanOutcome(run *models.ScanRun) abs.ScanOutcome {
	var result evt.ScanRunResult
	if len(run.ResultPayload) > 0 {
		_ = json.Unmarshal(run.ResultPayload, &result)
	}
	switch {
	case result.Missing > 0 && result.New == 0 && result.Updated == 0 && result.Unchanged == 0:
		return abs.ScanRemoved
	case result.New > 0 || result.Updated > 0 || result.Missing > 0:
		return abs.ScanUpdated
	default:
		return abs.ScanUpToDate
	}
}

// ProbeFile implements abs.CatalogEditor with the arguments Audiobookshelf's
// ffprobe module passes.
func (e *ABSCatalogEditor) ProbeFile(ctx context.Context, path string) ([]byte, error) {
	bin := "ffprobe"
	if e.FFprobePath != nil {
		if p := e.FFprobePath(); p != "" {
			bin = p
		}
	}
	ctx, cancel := context.WithTimeout(ctx, editProbeTimeout)
	defer cancel()
	args := []string{"-hide_banner", "-loglevel", "fatal", "-show_error", "-show_format",
		"-show_streams", "-show_programs", "-show_chapters", "-show_private_data", "-print_format", "json", path}
	out, err := fspath.CommandContext(ctx, bin, args...).Output()
	if err != nil {
		return nil, fmt.Errorf("ffprobe: %w", err)
	}
	if !json.Valid(out) {
		return nil, errors.New("ffprobe: output is not JSON")
	}
	return out, nil
}

// authorKind and narratorKindInt are the item_people.kind values of audiobook credits.
var (
	authorKind      = int(models.PersonKindAuthor)
	narratorKindInt = int(models.PersonKindNarrator)
)

// RenameAuthor implements abs.CatalogEditor. Silo's author is a person,
// shared by every library, so a rename renames the person wherever they
// are credited. The books' credits take the crew lock, since a rescan would
// otherwise credit the name their tags carry again.
func (e *ABSCatalogEditor) RenameAuthor(ctx context.Context, authorID, name string) (string, bool, error) {
	return e.UpdateAuthor(ctx, authorID, &name, nil)
}

// UpdateAuthor atomically renames or merges an audiobook author and optionally
// updates the resulting author's bio in a single transaction, so a description
// write failure cannot leave a half-applied rename or merge committed.
func (e *ABSCatalogEditor) UpdateAuthor(ctx context.Context, authorID string, name, description *string) (string, bool, error) {
	id, err := strconv.ParseInt(authorID, 10, 64)
	if err != nil {
		return "", false, fmt.Errorf("author id %q: %w", authorID, err)
	}
	var books []string
	resultID, merged := id, false
	err = pgx.BeginFunc(ctx, e.Pool, func(tx pgx.Tx) error {
		if name != nil {
			var rerr error
			resultID, merged, books, rerr = renameAuthorInTx(ctx, tx, id, *name)
			if rerr != nil {
				return rerr
			}
		}
		if description != nil {
			if _, err := tx.Exec(ctx, `UPDATE people SET bio = $2, updated_at = NOW() WHERE id = $1`, resultID, *description); err != nil {
				return fmt.Errorf("update author description: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return "", false, err
	}
	if len(books) > 0 {
		e.changed(ctx, books...)
	}
	return strconv.FormatInt(resultID, 10), merged, nil
}

func renameAuthorInTx(ctx context.Context, tx pgx.Tx, id int64, name string) (resultID int64, merged bool, books []string, err error) {
	audiobookCreditKinds := []int{authorKind, narratorKindInt}
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT ip.content_id FROM item_people ip
		JOIN media_items mi ON mi.content_id = ip.content_id AND mi.type = 'audiobook'
		WHERE ip.person_id = $1 AND ip.kind = ANY($2)`, id, audiobookCreditKinds)
	if err != nil {
		return 0, false, nil, fmt.Errorf("list author books: %w", err)
	}
	if books, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		return 0, false, nil, fmt.Errorf("list author books: %w", err)
	}
	// Writing the books first takes their rows before any person or credit
	// row, the order a book edit locks them in.
	if _, err := tx.Exec(ctx, lockFieldsSQL, books, []int{lockCrew}); err != nil {
		return 0, false, nil, fmt.Errorf("lock author credits: %w", err)
	}
	target, err := mergeTargetAuthor(ctx, tx, id, name)
	if err != nil {
		return 0, false, nil, err
	}
	resultID = id
	switch target {
	case 0:
		if _, err := tx.Exec(ctx, `UPDATE people SET name = $2, updated_at = NOW() WHERE id = $1`, id, name); err != nil {
			return 0, false, nil, fmt.Errorf("rename author: %w", err)
		}
	default:
		resultID, merged = target, true
		if _, err := tx.Exec(ctx, `
			DELETE FROM item_people ip USING media_items mi
			WHERE mi.content_id = ip.content_id AND mi.type = 'audiobook'
			  AND ip.person_id = $1 AND ip.kind = ANY($3)
			  AND EXISTS (SELECT 1 FROM item_people t WHERE t.content_id = ip.content_id AND t.person_id = $2 AND t.kind = ip.kind)`, id, target, audiobookCreditKinds); err != nil {
			return 0, false, nil, fmt.Errorf("merge author credits: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE item_people ip SET person_id = $2 FROM media_items mi
			WHERE mi.content_id = ip.content_id AND mi.type = 'audiobook'
			  AND ip.person_id = $1 AND ip.kind = ANY($3)`, id, target, audiobookCreditKinds); err != nil {
			return 0, false, nil, fmt.Errorf("merge author credits: %w", err)
		}
	}
	return resultID, merged, books, nil
}

// mergeTargetAuthor returns the audiobook author a rename of id to name merges
// into: the oldest other one of that name whose external IDs do not conflict
// with id's, or 0 when there is none. It locks id and the candidates, lowest id
// first, until tx ends, and judges them as read under those locks. The lock
// stops updates and deletes of those rows but lets a new credit name them.
func mergeTargetAuthor(ctx context.Context, tx pgx.Tx, id int64, name string) (int64, error) {
	rows, err := tx.Query(ctx, `
		SELECT p.id FROM people p
		WHERE LOWER(p.name) = LOWER($1) AND p.id <> $2
		  AND EXISTS (SELECT 1 FROM item_people ip
		              JOIN media_items mi ON mi.content_id = ip.content_id AND mi.type = 'audiobook'
		              WHERE ip.person_id = p.id AND ip.kind = $3)`, name, id, authorKind)
	if err != nil {
		return 0, fmt.Errorf("find author to merge into: %w", err)
	}
	candidates, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, fmt.Errorf("find author to merge into: %w", err)
	}

	rows, err = tx.Query(ctx, `
		SELECT id, name, tmdb_id, imdb_id, tvdb_id, plex_guid, LOWER(name) = LOWER($2)
		FROM people WHERE id = ANY($1) ORDER BY id FOR NO KEY UPDATE`, append(candidates, id), name)
	if err != nil {
		return 0, fmt.Errorf("lock authors to merge: %w", err)
	}
	type lockedAuthor struct {
		person   models.Person
		sameName bool
	}
	locked, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (lockedAuthor, error) {
		var l lockedAuthor
		p := &l.person
		err := row.Scan(&p.ID, &p.Name, &p.TmdbID, &p.ImdbID, &p.TvdbID, &p.PlexGUID, &l.sameName)
		return l, err
	})
	if err != nil {
		return 0, fmt.Errorf("lock authors to merge: %w", err)
	}
	var source *models.Person
	var namesakes []models.Person
	for _, l := range locked {
		switch {
		case l.person.ID == id:
			source = &l.person
		case l.sameName:
			namesakes = append(namesakes, l.person)
		}
	}
	if source == nil {
		return 0, abs.ErrNotFound
	}
	for _, candidate := range namesakes {
		if !catalog.ExternalIDsConflict(*source, candidate) {
			return candidate.ID, nil
		}
	}
	return 0, nil
}

// SetAuthorDescription implements abs.CatalogEditor. Only people with a
// provider ID are refreshed from a provider, which an audiobook author named
// by tags does not have, so the description stays.
func (e *ABSCatalogEditor) SetAuthorDescription(ctx context.Context, authorID, description string) error {
	if _, err := e.Pool.Exec(ctx, `UPDATE people SET bio = $2, updated_at = NOW() WHERE id = $1::bigint`, authorID, description); err != nil {
		return fmt.Errorf("update author description: %w", err)
	}
	return nil
}

// SetAuthorImage implements abs.CatalogEditor. The photo it replaces is
// collected by people_artwork_revision_gc_update.
func (e *ABSCatalogEditor) SetAuthorImage(ctx context.Context, authorID string, image []byte, source string) error {
	var exists bool
	if err := e.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM people WHERE id = $1::bigint)`, authorID).Scan(&exists); err != nil {
		return fmt.Errorf("check author %s: %w", authorID, err)
	}
	if !exists {
		return abs.ErrNotFound
	}
	source = imageSource(image, source)
	res, err := e.cacheImage(ctx, image, source, "people", authorID, metadata.ImageProfile)
	if err != nil {
		return err
	}
	stored := metadata.CachedImageOriginalPath(res)
	tag, err := e.Pool.Exec(ctx, `
		UPDATE people SET photo_path = $2, photo_thumbhash = $3, photo_source_path = $4, updated_at = NOW()
		WHERE id = $1::bigint`, authorID, stored, res.Thumbhash, source)
	if err != nil || tag.RowsAffected() == 0 {
		if e.Detail != nil {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			_ = e.Detail.QueueArtworkRevisionGC(cleanupCtx, stored, metadata.ImageCacheImageProfile, time.Now().Add(time.Hour))
		}
		if err != nil {
			return fmt.Errorf("store author photo: %w", err)
		}
		return abs.ErrNotFound
	}
	return nil
}

// RenameSeries implements abs.CatalogEditor: every book in the series takes
// the new name and the series lock.
func (e *ABSCatalogEditor) RenameSeries(ctx context.Context, seriesID, name string) error {
	var books []string
	err := pgx.BeginFunc(ctx, e.Pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			UPDATE audiobook_series SET series_name = $2, updated_at = NOW()
			WHERE LOWER(series_name) = LOWER($1)
			RETURNING content_id`, seriesID, name)
		if err != nil {
			return fmt.Errorf("rename series: %w", err)
		}
		if books, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return fmt.Errorf("rename series: %w", err)
		}
		if _, err := tx.Exec(ctx, lockFieldsSQL, books, []int{lockSeries}); err != nil {
			return fmt.Errorf("lock renamed series: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	e.changed(ctx, books...)
	return nil
}

// changed drops cached views of the books and tells every server and realtime
// subscriber they changed, as the native metadata edit does.
func (e *ABSCatalogEditor) changed(ctx context.Context, contentIDs ...string) {
	if len(contentIDs) == 0 {
		return
	}
	sections.EvictResolvedListItems(contentIDs...)
	if e.EventBus == nil && e.Events == nil {
		return
	}
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	for _, id := range contentIDs {
		if e.EventBus != nil {
			if err := e.EventBus.Publish(pubCtx, cache.ChannelAdmin, cache.Event{Type: cache.EventItemUpdated, Payload: id}); err != nil {
				slog.WarnContext(ctx, "abs edit: failed to publish admin item update", "component", "audiobooks", "content_id", id, "error", err)
			}
			if err := e.EventBus.Publish(pubCtx, cache.ChannelCatalog, cache.Event{Type: cache.EventCatalogItemChanged, Payload: id}); err != nil {
				slog.WarnContext(ctx, "abs edit: failed to publish catalog item change", "component", "audiobooks", "content_id", id, "error", err)
			}
		}
		if e.Events != nil {
			if err := e.Events.PublishJSON(pubCtx, evt.ChannelCatalog, "catalog.item.changed", notifications.NewCatalogItemChange(0, id, "metadata_updated"), evt.PublishOptions{}); err != nil {
				slog.WarnContext(ctx, "abs edit: failed to publish realtime item change", "component", "audiobooks", "content_id", id, "error", err)
			}
		}
	}
}
