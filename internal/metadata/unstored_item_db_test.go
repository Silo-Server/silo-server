package metadata_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// interruptedTMDB runs meanwhile once, after the match chose its movie and
// before the movie is stored.
type interruptedTMDB struct {
	*stubTMDB
	meanwhile func()
}

func (p *interruptedTMDB) GetMetadata(ctx context.Context, req metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	if run := p.meanwhile; run != nil {
		p.meanwhile = nil
		run()
	}
	return p.stubTMDB.GetMetadata(ctx, req)
}

// retryMatches makes the library's queued movies due and ingests it again.
func (h *ingestHarness) retryMatches(t *testing.T, folder *models.MediaFolder) {
	t.Helper()
	if _, err := h.pool.Exec(t.Context(), `UPDATE movie_match_queue SET available_at = NOW() WHERE media_folder_id = $1`, folder.ID); err != nil {
		t.Fatal(err)
	}
	h.ingest(t, folder)
}

func (h *ingestHarness) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := h.pool.QueryRow(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// session opens a connection outside the pool. The pool can have as few as four,
// which a match and an Identify that wait for each other need themselves.
func (h *ingestHarness) session(t *testing.T) *pgx.Conn {
	t.Helper()
	conn, err := pgx.ConnectConfig(context.Background(), h.pool.Config().ConnConfig)
	if err != nil {
		t.Errorf("opening a session: %v", err)
	}
	return conn
}

// hold runs a locking statement in a transaction of its own and returns what
// lets the locks go.
func (h *ingestHarness) hold(t *testing.T, lock string, args ...any) (release func()) {
	t.Helper()
	conn := h.session(t)
	if conn == nil {
		return func() {}
	}
	if _, err := conn.Exec(context.Background(), `BEGIN`); err != nil {
		t.Error(err)
	}
	if _, err := conn.Exec(context.Background(), lock, args...); err != nil {
		t.Errorf("%s: %v", lock, err)
	}
	return func() {
		_, _ = conn.Exec(context.Background(), `ROLLBACK`)
		_ = conn.Close(context.Background())
	}
}

// waitForBlocked returns once that many sessions wait for a lock.
func (h *ingestHarness) waitForBlocked(t *testing.T, sessions int) {
	h.eventually(t, `SELECT COUNT(*) >= $1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`, sessions)
}

// eventually reports whether the condition came true.
func (h *ingestHarness) eventually(t *testing.T, condition string, args ...any) bool {
	conn := h.session(t)
	if conn == nil {
		return false
	}
	defer func() { _ = conn.Close(context.Background()) }()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for met := false; !met; {
		if err := conn.QueryRow(ctx, condition, args...).Scan(&met); err != nil {
			t.Errorf("waiting for %s: %v", condition, err)
			return false
		}
	}
	return true
}

const libraryMembersSQL = `SELECT COUNT(*) FROM media_item_libraries WHERE content_id = $1 AND media_folder_id = $2`

// TestUntaggedMovieIsStoredUnderItsMatchDB covers movies without a provider
// tag. A match stores one under the match's ID from the start: a temporary
// local ID would cost a rename across every table. Without a match the movie
// is still stored and listed, and a later match keeps what a profile saved.
func TestUntaggedMovieIsStoredUnderItsMatchDB(t *testing.T) {
	heat := catalogMovie{tmdb: "9490001", imdb: "tt9490001", title: "Heat Alpha", year: 1995}
	late := catalogMovie{tmdb: "9490002", imdb: "tt9490002", title: "Late Bravo", year: 2001}
	tmdb := &stubTMDB{movies: []catalogMovie{heat}}
	h := newIngestHarness(t, tmdb)
	folder := h.movieLibrary(t, filepath.Join(t.TempDir(), "Movies"))
	heatFile := writeMovieFile(t, filepath.Join(folder.Paths[0], "Heat Alpha (1995)"), "Heat Alpha (1995).mkv")
	heat4K := writeMovieFile(t, filepath.Join(folder.Paths[0], "Heat Alpha (1995)"), "Heat Alpha (1995) - 2160p.mkv")
	lateFile := writeMovieFile(t, filepath.Join(folder.Paths[0], "Late Bravo (2001)"), "Late Bravo (2001).mkv")
	h.ingest(t, folder)

	heatItem := h.expectMatched(t, heatFile, heat)
	h.expectMatched(t, heat4K, heat)
	if n := h.count(t, libraryMembersSQL, heatItem.contentID, folder.ID); n != 1 {
		t.Errorf("Heat Alpha has %d memberships, want 1", n)
	}
	for _, path := range []string{heatFile, heat4K} {
		if n := h.count(t, `SELECT COUNT(*) FROM catalog_item_change_events WHERE content_id = $1`, contentid.ForLocal(path)); n != 0 {
			t.Errorf("%s was stored under a temporary ID first", filepath.Base(path))
		}
	}

	local := contentid.ForLocal(lateFile)
	if got := h.itemOf(t, lateFile); got.contentID != local || got.status != "unmatched" {
		t.Fatalf("the movie without a match is on %+v, want unmatched %s", got, local)
	}
	if n := h.count(t, libraryMembersSQL, local, folder.ID); n != 1 {
		t.Errorf("the movie without a match has %d memberships, want 1", n)
	}
	if _, err := h.pool.Exec(t.Context(), `UPDATE media_items SET custom_tags = '{keep}' WHERE content_id = $1`, local); err != nil {
		t.Fatal(err)
	}

	tmdb.mu.Lock()
	tmdb.movies = append(tmdb.movies, late)
	tmdb.mu.Unlock()
	h.retryMatches(t, folder)
	lateItem := h.expectMatched(t, lateFile, late)
	if n := h.count(t, `SELECT COUNT(*) FROM media_items WHERE content_id = $1 AND custom_tags = '{keep}'`, lateItem.contentID); n != 1 {
		t.Error("the late match lost the movie's custom tags")
	}
	if n := h.count(t, `SELECT COUNT(*) FROM media_items WHERE content_id = $1`, local); n != 0 {
		t.Error("the late match left the local item behind")
	}
}

// TestReturningMovieKeepsItsFavoriteDB covers a movie whose item is gone while a
// favorite still names its local ID, as after its library was deleted and
// added again.
func TestReturningMovieKeepsItsFavoriteDB(t *testing.T) {
	movie := catalogMovie{tmdb: "9490005", imdb: "tt9490005", title: "Returning Echo", year: 2004}
	tmdb := &stubTMDB{}
	h := newIngestHarness(t, tmdb)
	folder := h.movieLibrary(t, filepath.Join(t.TempDir(), "Movies"))
	path := writeMovieFile(t, filepath.Join(folder.Paths[0], "Returning Echo (2004)"), "Returning Echo (2004).mkv")
	h.ingest(t, folder)

	var userID int
	if err := h.pool.QueryRow(t.Context(), `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, path).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = h.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	local := contentid.ForLocal(path)
	if _, err := h.pool.Exec(t.Context(), `INSERT INTO user_favorites (user_id, profile_id, media_item_id) VALUES ($1, 'profile', $2)`, userID, local); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{`DELETE FROM media_files WHERE content_id = $1`, `DELETE FROM media_items WHERE content_id = $1`} {
		if _, err := h.pool.Exec(t.Context(), query, local); err != nil {
			t.Fatal(err)
		}
	}
	tmdb.mu.Lock()
	tmdb.movies = append(tmdb.movies, movie)
	tmdb.mu.Unlock()
	h.ingest(t, folder)
	item := h.expectMatched(t, path, movie)
	if n := h.count(t, `SELECT COUNT(*) FROM user_favorites WHERE user_id = $1 AND media_item_id = $2`, userID, item.contentID); n != 1 {
		t.Error("the returning movie lost its favorite")
	}
}

// TestFavoriteMadeWhileProvidersAnsweredIsKeptDB covers a new movie that another
// server stores during its match. A favorite made then names the local ID, which
// the queue had found unused.
func TestFavoriteMadeWhileProvidersAnsweredIsKeptDB(t *testing.T) {
	movie := catalogMovie{tmdb: "9490011", imdb: "tt9490011", title: "Brief Alpha", year: 2011}
	for _, tc := range []struct {
		name string
		// linked says whether the other server got to link the file. If so,
		// something removes the item and the link again.
		linked bool
	}{
		{name: "the item is gone again", linked: true},
		{name: "the file is not linked yet", linked: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmdb := &interruptedTMDB{stubTMDB: &stubTMDB{movies: []catalogMovie{movie}}}
			h := newIngestHarness(t, tmdb)
			folder := h.movieLibrary(t, filepath.Join(t.TempDir(), "Movies"))
			path := writeMovieFile(t, filepath.Join(folder.Paths[0], "Brief Alpha (2011)"), "Brief Alpha (2011).mkv")
			local := contentid.ForLocal(path)
			var userID int
			if err := h.pool.QueryRow(t.Context(), `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, path).Scan(&userID); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = h.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
			tmdb.meanwhile = func() {
				ctx, files := context.Background(), scanner.NewFileRepository(h.pool)
				var fileID int
				if err := h.pool.QueryRow(ctx, `SELECT id FROM media_files WHERE file_path = $1`, path).Scan(&fileID); err != nil {
					t.Error(err)
					return
				}
				exec := func(query string, args ...any) {
					if _, err := h.pool.Exec(ctx, query, args...); err != nil {
						t.Error(err)
					}
				}
				exec(`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'movie', 'Brief Alpha', 'pending')`, local)
				exec(`INSERT INTO user_favorites (user_id, profile_id, media_item_id) VALUES ($1, 'profile', $2)`, userID, local)
				if !tc.linked {
					return
				}
				if err := files.UpdateContentID(ctx, fileID, path, local); err != nil {
					t.Error(err)
				}
				exec(`DELETE FROM media_items WHERE content_id = $1`, local)
				if unlinked, err := files.UnlinkContentID(ctx, fileID, local); err != nil || !unlinked {
					t.Errorf("unlinking the file: %v, %v", unlinked, err)
				}
			}
			h.ingest(t, folder)
			item := h.expectMatched(t, path, movie)
			if n := h.count(t, `SELECT COUNT(*) FROM user_favorites WHERE user_id = $1 AND media_item_id = $2`, userID, item.contentID); n != 1 {
				t.Error("the movie lost its favorite")
			}
			if tmdb.searches != 1 {
				t.Errorf("the match searched the provider %d times, want 1", tmdb.searches)
			}
		})
	}
}

// TestMatchLeavesAMovieStoredMeanwhileAloneDB covers another server storing the
// same movie under another ID while this match is about to store it. The
// provider ID can have one owner. The match must join that movie, not write its
// own text and IDs over it.
func TestMatchLeavesAMovieStoredMeanwhileAloneDB(t *testing.T) {
	movie := catalogMovie{tmdb: "9490006", imdb: "tt9490006", title: "Contested Foxtrot", year: 2007}
	tmdb := &interruptedTMDB{stubTMDB: &stubTMDB{movies: []catalogMovie{movie}}}
	h := newIngestHarness(t, tmdb)
	folder := h.movieLibrary(t, filepath.Join(t.TempDir(), "Movies"))
	path := writeMovieFile(t, filepath.Join(folder.Paths[0], "Contested Foxtrot (2007)"), "Contested Foxtrot (2007).mkv")
	other := h.movieLibrary(t, filepath.Join(t.TempDir(), "Other"))

	// Hold the file's row so the match, which has found no such movie, waits to
	// store it. Store the other server's movie, then let the match go on.
	stored := make(chan error, 1)
	tmdb.meanwhile = func() {
		tx, err := h.pool.Begin(context.Background())
		if err == nil {
			_, err = tx.Exec(context.Background(), `SELECT 1 FROM media_files WHERE file_path = $1 FOR UPDATE`, path)
		}
		if err != nil {
			stored <- err
			return
		}
		go func() {
			defer func() { _ = tx.Rollback(context.Background()) }()
			h.waitForBlocked(t, 1)
			_, err := h.pool.Exec(t.Context(), `WITH theirs AS (
						INSERT INTO media_items (content_id, type, title, overview, status, imdb_id, locked_fields, default_metadata_language)
						VALUES ('movie-imdb-tt9490006', 'movie', 'Titre original', 'Leur description', 'matched', 'tt9490006', '{1}', 'fr') RETURNING content_id
					), member AS (
						INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT content_id, $1::int FROM theirs
					), file AS (
						INSERT INTO media_files (media_folder_id, file_path, content_id) SELECT $1::int, $2, content_id FROM theirs
					) INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id) SELECT content_id, 'movie', p, v
					FROM theirs, (VALUES ('imdb', 'tt9490006'), ('tvdb', '949006')) AS ids(p, v)`, other.ID, filepath.Join(other.Paths[0], "Contested Foxtrot.mkv"))
			stored <- err
		}()
	}
	h.ingest(t, folder)
	if tmdb.meanwhile != nil {
		t.Fatal("the match never asked for the movie")
	}
	if err := <-stored; err != nil {
		t.Fatal(err)
	}
	if got := h.itemOf(t, path); got.contentID != "movie-imdb-tt9490006" {
		t.Errorf("the match put the file on %+v, want the other server's movie", got)
	}
	if n := h.count(t, `SELECT COUNT(*) FROM media_items mi
		JOIN media_item_provider_ids p ON p.content_id = mi.content_id AND (p.provider, p.provider_id) IN (('imdb', 'tt9490006'), ('tvdb', '949006'))
		WHERE mi.content_id = 'movie-imdb-tt9490006' AND mi.title = 'Titre original' AND mi.overview = 'Leur description' AND mi.default_metadata_language = 'fr'
			AND mi.imdb_id = 'tt9490006' AND mi.locked_fields = '{1}'`); n != 2 {
		t.Error("the match replaced the text, IDs or locks of the movie it joined")
	}
}

// TestSecondServerJoinsANewMovieAtOnceDB covers two servers that match two
// versions of a new movie at the same moment. The one that stores it second
// joins the movie in the same attempt. A retry would come after the scan, and
// until then the version and its extras would belong to no movie.
func TestSecondServerJoinsANewMovieAtOnceDB(t *testing.T) {
	movie := catalogMovie{tmdb: "9490012", imdb: "tt9490012", title: "Shared Golf", year: 2012}
	tmdb := &interruptedTMDB{stubTMDB: &stubTMDB{movies: []catalogMovie{movie}}}
	second, first := newIngestHarness(t, tmdb), newIngestHarness(t, tmdb.stubTMDB)
	folder := second.movieLibrary(t, filepath.Join(t.TempDir(), "Movies"))
	hd, uhd := filepath.Join(folder.Paths[0], "HD", "Shared Golf (2012)"), filepath.Join(folder.Paths[0], "UHD", "Shared Golf (2012)")
	hdFile, uhdFile := writeMovieFile(t, hd, "Shared Golf (2012).mkv"), writeMovieFile(t, uhd, "Shared Golf (2012).mkv")
	trailer := writeMovieFile(t, filepath.Join(hd, "trailers"), "Teaser.mkv")
	scan, err := second.scan.ScanFolder(t.Context(), folder)
	if err == nil {
		// The trailer now waits for the match of the movie beside it.
		err = second.scan.RetryDeferredExtras(t.Context(), folder, scan)
	}
	if err != nil {
		t.Fatal(err)
	}
	match := func(h *ingestHarness, dir string) error {
		_, err := h.worker.ProcessBatchByFolderAndPathPrefix(t.Context(), folder.ID, dir, time.Now().Add(time.Hour))
		return err
	}

	// Hold the file's row so the second server, which has found no such movie,
	// waits to store it. Let the first one store it, then let go.
	stored := make(chan error, 1)
	tmdb.meanwhile = func() {
		tx, err := second.pool.Begin(context.Background())
		if err == nil {
			_, err = tx.Exec(context.Background(), `SELECT 1 FROM media_files WHERE file_path = $1 FOR UPDATE`, hdFile)
		}
		if err != nil {
			stored <- err
			return
		}
		go func() {
			defer func() { _ = tx.Rollback(context.Background()) }()
			second.waitForBlocked(t, 1)
			stored <- match(first, uhd)
		}()
	}
	if err := match(second, hd); err != nil {
		t.Fatal(err)
	}
	if tmdb.meanwhile != nil {
		t.Fatal("the match never asked for the movie")
	}
	if err := <-stored; err != nil {
		t.Fatal(err)
	}
	item := second.expectMatched(t, uhdFile, movie)
	second.expectMatched(t, hdFile, movie)
	if n := second.count(t, `SELECT COUNT(*) FROM media_files mf JOIN media_extras e ON e.content_id = mf.extra_id WHERE mf.file_path = $1 AND e.parent_id = $2`, trailer, item.contentID); n != 1 {
		t.Error("the trailer beside the second version isn't the movie's")
	}
	if n := second.count(t, `SELECT COUNT(*) FROM movie_match_queue WHERE media_folder_id = $1`, folder.ID); n != 0 {
		t.Errorf("%d versions still wait for a match", n)
	}
}

// TestNewVersionOutlivesTheMovieItJoinsDB covers a library clean-up that began
// before a new version joined a movie, so it doesn't see that file. The version
// must end up on a movie in its library, matched once.
func TestNewVersionOutlivesTheMovieItJoinsDB(t *testing.T) {
	const removeMembership, removeMovie = `DELETE FROM media_item_libraries WHERE content_id = $1`, `DELETE FROM media_items WHERE content_id = $1`
	for i, tc := range []struct {
		name string
		// The clean-up runs first, waits until the match needs what that
		// locked, and with linked until the file is on the movie, then runs then.
		first, then string
		linked      bool
	}{
		// The match must not hold the movie while it waits for the membership,
		// or the two wait for each other.
		{name: "movie removed before the link", first: removeMembership, then: removeMovie},
		{name: "movie removed after the link", first: `SELECT 1 FROM media_items WHERE content_id = $1 FOR NO KEY UPDATE`, then: removeMovie, linked: true},
		{name: "movie kept in another library", first: `SELECT 1 FROM media_items WHERE content_id = $1 FOR NO KEY UPDATE`, then: removeMembership, linked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			movie := catalogMovie{tmdb: fmt.Sprint(9490015 + 10*i), imdb: fmt.Sprint("tt", 9490015+10*i), title: "Closing Juliet", year: 2015}
			tmdb := &interruptedTMDB{stubTMDB: &stubTMDB{movies: []catalogMovie{movie}}}
			h := newIngestHarness(t, tmdb)
			folder := h.movieLibrary(t, filepath.Join(t.TempDir(), "Movies"))
			hd := writeMovieFile(t, filepath.Join(folder.Paths[0], "HD", "Closing Juliet (2015)"), "Closing Juliet (2015).mkv")
			h.ingest(t, folder)
			contentID := h.expectMatched(t, hd, movie).contentID
			// An ID an admin added goes with the movie: the version that stores it
			// again has only the providers' answer.
			if _, err := h.pool.Exec(t.Context(), `INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id) VALUES ($1, 'movie', 'tvdb', $1)`, contentID); err != nil {
				t.Fatal(err)
			}
			addedIDs := 0
			if tc.then == removeMembership {
				addedIDs = 1
			}
			uhd := writeMovieFile(t, filepath.Join(folder.Paths[0], "UHD", "Closing Juliet (2015)"), "Closing Juliet (2015).mkv")

			removed := make(chan error, 1)
			tmdb.meanwhile = func() {
				tx, err := h.pool.Begin(context.Background())
				if err == nil {
					_, err = tx.Exec(context.Background(), tc.first, contentID)
				}
				if err != nil {
					removed <- err
					return
				}
				go func() {
					defer func() { _ = tx.Rollback(context.Background()) }()
					if tc.linked {
						h.eventually(t, `SELECT EXISTS (SELECT 1 FROM media_files WHERE file_path = $1 AND content_id = $2)`, uhd, contentID)
					}
					h.waitForBlocked(t, 1)
					// The match waits for this transaction, so waiting for the
					// match would be a deadlock.
					_, err := tx.Exec(context.Background(), `SET LOCAL lock_timeout = '200ms'`)
					if err == nil {
						_, err = tx.Exec(context.Background(), tc.then, contentID)
					}
					if err == nil {
						err = tx.Commit(context.Background())
					}
					removed <- err
				}()
			}
			h.ingest(t, folder)
			if tmdb.meanwhile != nil {
				t.Fatal("the match never asked for the movie")
			}
			if err := <-removed; err != nil {
				t.Fatal(err)
			}
			h.expectMatched(t, uhd, movie)
			if n := h.count(t, `SELECT COUNT(*) FROM media_item_provider_ids WHERE content_id = $1 AND provider = 'tvdb'`, contentID); n != addedIDs {
				t.Errorf("the movie has %d added IDs, want %d", n, addedIDs)
			}
			if n := h.count(t, libraryMembersSQL, contentID, folder.ID); n != 1 {
				t.Errorf("the movie is in its library %d times, want once", n)
			}
			if n := h.count(t, `SELECT COUNT(*) FROM movie_match_queue WHERE last_error <> ''`); n != 0 {
				t.Error("the version had to be matched again")
			}
		})
	}
}

// TestNewVersionOutlivesAMovieRemovedOnceItJoinedDB covers a clean-up that
// removes the movie right after a new version joined it, before the match reads
// it. The match must store the movie again without asking the providers again.
func TestNewVersionOutlivesAMovieRemovedOnceItJoinedDB(t *testing.T) {
	movie := catalogMovie{tmdb: "9490018", imdb: "tt9490018", title: "Vanishing Mike", year: 2018}
	tmdb := &interruptedTMDB{stubTMDB: &stubTMDB{movies: []catalogMovie{movie}}}
	h := newIngestHarness(t, tmdb)
	folder := h.movieLibrary(t, filepath.Join(t.TempDir(), "Movies"))
	hd := writeMovieFile(t, filepath.Join(folder.Paths[0], "HD", "Vanishing Mike (2018)"), "Vanishing Mike (2018).mkv")
	h.ingest(t, folder)
	contentID := h.expectMatched(t, hd, movie).contentID
	uhd := writeMovieFile(t, filepath.Join(folder.Paths[0], "UHD", "Vanishing Mike (2018)"), "Vanishing Mike (2018).mkv")

	// The match stops before its link commits. The clean-up queues for the
	// movies meanwhile, so it runs before the match's next read of them.
	removed := make(chan error, 1)
	tmdb.meanwhile = func() {
		membership := h.hold(t, `LOCK TABLE media_item_libraries IN SHARE MODE`)
		go func() {
			h.waitForBlocked(t, 1)
			go func() {
				removed <- pgx.BeginFunc(context.Background(), h.pool, func(tx pgx.Tx) error {
					if _, err := tx.Exec(context.Background(), `LOCK TABLE media_items IN ACCESS EXCLUSIVE MODE`); err != nil {
						return err
					}
					_, err := tx.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID)
					return err
				})
			}()
			h.waitForBlocked(t, 2)
			membership()
		}()
	}
	h.ingest(t, folder)
	if tmdb.meanwhile != nil {
		t.Fatal("the match never asked for the movie")
	}
	if err := <-removed; err != nil {
		t.Fatal(err)
	}
	h.expectMatched(t, uhd, movie)
	if n := h.count(t, libraryMembersSQL, contentID, folder.ID); n != 1 {
		t.Errorf("the movie is in its library %d times, want once", n)
	}
	if n := h.count(t, `SELECT COUNT(*) FROM movie_match_queue WHERE last_error <> ''`); n != 0 {
		t.Error("the version had to be matched again")
	}
}

// TestNewVersionMovesWithTheMovieItJoinsDB covers a new version that joins a
// movie while an admin's Identify gives that movie another ID. A version left on
// the old ID would be in no library until the next scan.
func TestNewVersionMovesWithTheMovieItJoinsDB(t *testing.T) {
	movie := catalogMovie{tmdb: "9490013", imdb: "tt9490013", title: "Leaving Hotel", year: 2013}
	corrected := catalogMovie{tmdb: "9490014", imdb: "tt9490014", title: "Arriving India", year: 2013}
	tmdb := &interruptedTMDB{stubTMDB: &stubTMDB{movies: []catalogMovie{movie, corrected}}}
	h := newIngestHarness(t, tmdb)
	folder := h.movieLibrary(t, filepath.Join(t.TempDir(), "Movies"))
	hd := writeMovieFile(t, filepath.Join(folder.Paths[0], "HD", "Leaving Hotel (2013)"), "Leaving Hotel (2013).mkv")
	h.ingest(t, folder)
	wrong := h.expectMatched(t, hd, movie).contentID
	uhd := writeMovieFile(t, filepath.Join(folder.Paths[0], "UHD", "Leaving Hotel (2013)"), "Leaving Hotel (2013).mkv")

	// The match stops after it linked the file and before that commits. The
	// Identify then stops before it moves the movie, until the match has the
	// file on the movie and wants to save the movie as well.
	identified := make(chan error, 1)
	tmdb.meanwhile = func() {
		membership := h.hold(t, `LOCK TABLE media_item_libraries IN SHARE MODE`)
		movieRow := h.hold(t, `SELECT 1 FROM media_items WHERE content_id = $1 FOR SHARE`, wrong)
		go func() {
			defer movieRow()
			defer membership()
			h.waitForBlocked(t, 1)
			go func() {
				_, err := h.service.Process(context.Background(), metadata.ProcessRequest{
					ContentID: wrong, FolderID: strconv.Itoa(folder.ID), ProviderIDs: map[string]string{"tmdb": corrected.tmdb}, Mode: metadata.ModeIdentify,
				})
				identified <- err
			}()
			h.waitForBlocked(t, 2)
			membership()
			// Until its session wakes up, the match still counts as waiting for
			// the first lock.
			if !h.eventually(t, `SELECT EXISTS (SELECT 1 FROM media_files WHERE file_path = $1 AND content_id = $2)`, uhd, wrong) {
				return
			}
			h.waitForBlocked(t, 2)
		}()
	}
	h.ingest(t, folder)
	if tmdb.meanwhile != nil {
		t.Fatal("the match never asked for the movie")
	}
	if err := <-identified; err != nil {
		t.Fatal(err)
	}
	if n := h.count(t, `SELECT COUNT(*) FROM movie_match_queue WHERE last_error LIKE '%deadlock%'`); n != 0 {
		t.Error("the match and the Identify deadlocked")
	}
	h.retryMatches(t, folder)
	h.expectMatched(t, hd, corrected)
	h.expectMatched(t, uhd, corrected)
	if n := h.count(t, `SELECT COUNT(*) FROM media_items WHERE content_id = $1`, wrong); n != 0 {
		t.Errorf("%s is back without a file", wrong)
	}
}

// TestJoinedMovieIsNotStoredAgainAfterItMovedDB covers an Identify that moves a
// movie, with the version that just joined it, before that version's match saves
// it. Saved under its old ID, the movie would come back without a file.
func TestJoinedMovieIsNotStoredAgainAfterItMovedDB(t *testing.T) {
	movie := catalogMovie{tmdb: "9490016", imdb: "tt9490016", title: "Moving Kilo", year: 2016}
	corrected := catalogMovie{tmdb: "9490017", imdb: "tt9490017", title: "Moved Lima", year: 2016}
	tmdb := &interruptedTMDB{stubTMDB: &stubTMDB{movies: []catalogMovie{movie, corrected}}}
	h := newIngestHarness(t, tmdb)
	folder := h.movieLibrary(t, filepath.Join(t.TempDir(), "Movies"))
	hd := writeMovieFile(t, filepath.Join(folder.Paths[0], "HD", "Moving Kilo (2016)"), "Moving Kilo (2016).mkv")
	h.ingest(t, folder)
	wrong := h.expectMatched(t, hd, movie).contentID
	uhd := writeMovieFile(t, filepath.Join(folder.Paths[0], "UHD", "Moving Kilo (2016)"), "Moving Kilo (2016).mkv")

	moved := make(chan error, 1)
	tmdb.meanwhile = func() {
		membership := h.hold(t, `LOCK TABLE media_item_libraries IN SHARE MODE`)
		go func() {
			defer membership()
			h.waitForBlocked(t, 1)
			// The match reads the movie's provider IDs once it linked the file.
			moved <- pgx.BeginFunc(context.Background(), h.pool, func(tx pgx.Tx) error {
				if _, err := tx.Exec(context.Background(), `LOCK TABLE media_item_provider_ids IN ACCESS EXCLUSIVE MODE`); err != nil {
					return err
				}
				membership()
				h.eventually(t, `SELECT EXISTS (SELECT 1 FROM media_files WHERE file_path = $1 AND content_id = $2)`, uhd, wrong)
				h.waitForBlocked(t, 1)
				if _, err := tx.Exec(context.Background(), `SELECT silo_rename_content_ids(ARRAY[$1], ARRAY[$2])`, wrong, "movie-tmdb-"+corrected.tmdb); err != nil {
					return err
				}
				if _, err := tx.Exec(context.Background(), `DELETE FROM media_item_provider_ids WHERE content_id = $1`, "movie-tmdb-"+corrected.tmdb); err != nil {
					return err
				}
				_, err := tx.Exec(context.Background(), `UPDATE media_items SET tmdb_id = $2, imdb_id = $3 WHERE content_id = $1`, "movie-tmdb-"+corrected.tmdb, corrected.tmdb, corrected.imdb)
				return err
			})
		}()
	}
	h.ingest(t, folder)
	if tmdb.meanwhile != nil {
		t.Fatal("the match never asked for the movie")
	}
	if err := <-moved; err != nil {
		t.Fatal(err)
	}
	h.expectMatched(t, uhd, corrected)
	if n := h.count(t, `SELECT COUNT(*) FROM media_items WHERE content_id = $1`, wrong); n != 0 {
		t.Errorf("%s is back without a file", wrong)
	}
}

// TestMovieIsLinkedBeforeItsMatchWhereOthersTakeItsFileDB covers the two setups
// where another job takes a file without an item while the providers answer: a
// mixed library's series job, and the fallback that runs with the TV queue off.
func TestMovieIsLinkedBeforeItsMatchWhereOthersTakeItsFileDB(t *testing.T) {
	for _, tc := range []struct {
		name, library string
		tvQueue       bool
	}{{"mixed library", "mixed", true}, {"TV queue off", "movies", false}} {
		t.Run(tc.name, func(t *testing.T) {
			movie := catalogMovie{tmdb: "9490004", imdb: "tt9490004", title: "Mixed Delta", year: 1993}
			tmdb := &interruptedTMDB{stubTMDB: &stubTMDB{movies: []catalogMovie{movie}}}
			h := newIngestHarness(t, tmdb)
			h.worker.SetSeriesRootClaimer(metadata.NewSeriesRootMatchQueueRepository(h.pool), tc.tvQueue)
			folder := h.library(t, tc.library, filepath.Join(t.TempDir(), "Films"))
			path := writeMovieFile(t, filepath.Join(folder.Paths[0], "Mixed Delta (1993)"), "Mixed Delta (1993).mkv")
			var linked string
			tmdb.meanwhile = func() { linked = h.itemOf(t, path).contentID }
			h.ingest(t, folder)
			h.expectMatched(t, path, movie)
			if linked == "" {
				t.Error("the film's file was unlinked while its match ran")
			}
		})
	}
}

// TestLibraryDeletionSeesAMovieBeingStoredDB covers a library deleted while a
// match stores a movie in it. Deletion disables the library and then looks for
// its items. It must wait for the match, or the movie stays behind without a
// file or a library.
func TestLibraryDeletionSeesAMovieBeingStoredDB(t *testing.T) {
	movie := catalogMovie{tmdb: "9490007", imdb: "tt9490007", title: "Deleted Golf", year: 2008}
	tmdb := &interruptedTMDB{stubTMDB: &stubTMDB{movies: []catalogMovie{movie}}}
	h := newIngestHarness(t, tmdb)
	folder := h.movieLibrary(t, filepath.Join(t.TempDir(), "Movies"))
	writeMovieFile(t, filepath.Join(folder.Paths[0], "Deleted Golf (2008)"), "Deleted Golf (2008).mkv")

	// Hold the membership table, so the match stops after it linked the file and
	// before it commits. Let the deletion get as far as it can, then let go.
	deleted := make(chan error, 1)
	tmdb.meanwhile = func() {
		tx, err := h.pool.Begin(context.Background())
		if err == nil {
			_, err = tx.Exec(context.Background(), `LOCK TABLE media_item_libraries IN SHARE MODE`)
		}
		if err != nil {
			deleted <- err
			return
		}
		go func() {
			defer func() { _ = tx.Rollback(context.Background()) }()
			h.waitForBlocked(t, 1)
			go func() {
				_, err := h.pool.Exec(context.Background(), `UPDATE media_folders SET enabled = false WHERE id = $1`, folder.ID)
				if err == nil {
					_, err = h.folders.DeleteWithStats(context.Background(), folder.ID, nil)
				}
				deleted <- err
			}()
			h.waitForBlocked(t, 2)
		}()
	}
	_, err := h.executor.IngestFolder(t.Context(), folder)
	if tmdb.meanwhile != nil {
		t.Fatalf("the match never asked for the movie: %v", err)
	}
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	if n := h.count(t, `SELECT COUNT(*) FROM media_items WHERE content_id = 'movie-tmdb-9490007'`); n != 0 {
		t.Error("the deleted library left its movie behind")
	}
}

// TestMatchKeepsAChangeMadeWhileProvidersAnsweredDB covers what can happen to
// a file, its library or the movie between choosing a movie's match and storing
// it. The match must keep each of those changes, and must join the same movie
// when it exists by then.
func TestMatchKeepsAChangeMadeWhileProvidersAnsweredDB(t *testing.T) {
	movie := catalogMovie{tmdb: "9490003", imdb: "tt9490003", title: "Meanwhile Charlie", year: 1999}
	target := "movie-tmdb-" + movie.tmdb
	const linkToOther = `WITH other AS (
			INSERT INTO media_items (content_id, type, title, status) VALUES ('movie-tmdb-9490099', 'movie', 'Other', 'matched') RETURNING content_id
		), member AS (
			INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT content_id, $2::int FROM other
		) UPDATE media_files SET content_id = (SELECT content_id FROM other) WHERE id = $1::int`
	staysOnOther := func(t *testing.T, h *ingestHarness, _ *models.MediaFolder, path string) {
		if got := h.itemOf(t, path); got.contentID != "movie-tmdb-9490099" {
			t.Errorf("the file is on %q, want the other writer's item", got.contentID)
		}
		if n := h.count(t, `SELECT COUNT(*) FROM media_items WHERE content_id = $1`, target); n != 0 {
			t.Error("the match stored an item without a file")
		}
	}
	for _, tc := range []struct {
		name string
		// meanwhile is run with the file ID and library ID. With late it commits
		// only once the match waits for the file.
		meanwhile string
		late      bool
		check     func(t *testing.T, h *ingestHarness, folder *models.MediaFolder, path string)
	}{
		{name: "another writer links the file", meanwhile: linkToOther, check: staysOnOther},
		{name: "another writer is linking the file", meanwhile: linkToOther, late: true, check: staysOnOther},
		{
			name:      "the library is disabled",
			meanwhile: `UPDATE media_folders SET enabled = false WHERE id = $2::int AND $1::int > 0`,
			check: func(t *testing.T, h *ingestHarness, folder *models.MediaFolder, path string) {
				if n := h.count(t, `SELECT COUNT(*) FROM media_items WHERE content_id = ANY($1)`, []string{target, contentid.ForLocal(path)}); n != 0 {
					t.Error("the match added an item to a disabled library")
				}
				if _, err := h.pool.Exec(t.Context(), `UPDATE media_folders SET enabled = true WHERE id = $1`, folder.ID); err != nil {
					t.Fatal(err)
				}
				h.retryMatches(t, folder)
				h.expectMatched(t, path, movie)
			},
		},
		{
			name:      "a scan marks the file missing",
			meanwhile: `UPDATE media_files SET missing_since = NOW() WHERE id = $1::int AND $2::int > 0`,
			check: func(t *testing.T, h *ingestHarness, folder *models.MediaFolder, path string) {
				if n := h.count(t, `SELECT COUNT(*) FROM media_items WHERE content_id = ANY($1)`, []string{target, contentid.ForLocal(path)}); n != 0 {
					t.Error("the match listed a movie without a present file")
				}
			},
		},
		{
			name:      "the file moves to another library",
			meanwhile: `UPDATE media_files SET media_folder_id = (SELECT id FROM media_folders WHERE name = 'other of ' || $2::int) WHERE id = $1::int`,
			check: func(t *testing.T, h *ingestHarness, _ *models.MediaFolder, path string) {
				if got := h.itemOf(t, path); got.contentID != "" {
					t.Errorf("the match linked a file of another library to %q", got.contentID)
				}
			},
		},
		{
			// A scan that began after 2020 has not seen this file.
			name:      "the file was last seen before a running scan",
			meanwhile: `UPDATE media_files SET updated_at = '2020-01-01' WHERE id = $1::int AND $2::int > 0`,
			check: func(t *testing.T, h *ingestHarness, _ *models.MediaFolder, path string) {
				h.expectMatched(t, path, movie)
				if n := h.count(t, `SELECT COUNT(*) FROM media_files WHERE file_path = $1 AND updated_at = '2020-01-01'`, path); n != 1 {
					t.Error("the match made the file look seen, so the scan would keep it if it was deleted")
				}
			},
		},
		{
			// An item from before provider IDs named items.
			name: "the movie exists under a local ID",
			meanwhile: `WITH old AS (
					INSERT INTO media_items (content_id, type, title, status, imdb_id) SELECT 'local-94900030000000000000000000aa', 'movie', 'Meanwhile Charlie', 'matched', 'tt9490003' WHERE $1::int > 0 RETURNING content_id
				), member AS (
					INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT content_id, $2::int FROM old
				) INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id) SELECT content_id, 'movie', 'imdb', 'tt9490003' FROM old`,
			check: func(t *testing.T, h *ingestHarness, _ *models.MediaFolder, path string) {
				h.expectMatched(t, path, movie)
			},
		},
		{
			name: "another server stores the movie",
			meanwhile: `INSERT INTO media_items (content_id, type, title, status, tmdb_id, imdb_id, custom_tags)
				SELECT 'movie-tmdb-9490003', 'movie', 'Meanwhile Charlie', 'matched', '9490003', 'tt9490003', '{first}' WHERE $1::int > 0 AND $2::int > 0`,
			check: func(t *testing.T, h *ingestHarness, _ *models.MediaFolder, path string) {
				h.expectMatched(t, path, movie)
				if n := h.count(t, `SELECT COUNT(*) FROM media_items WHERE content_id = $1 AND custom_tags = '{first}'`, target); n != 1 {
					t.Error("the match replaced the item the other server stored")
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmdb := &interruptedTMDB{stubTMDB: &stubTMDB{movies: []catalogMovie{movie}}}
			h := newIngestHarness(t, tmdb)
			folder := h.movieLibrary(t, filepath.Join(t.TempDir(), "Movies"))
			other := h.movieLibrary(t, filepath.Join(t.TempDir(), "Other"))
			if _, err := h.pool.Exec(t.Context(), `UPDATE media_folders SET name = 'other of ' || $2::int WHERE id = $1`, other.ID, folder.ID); err != nil {
				t.Fatal(err)
			}
			path := writeMovieFile(t, filepath.Join(folder.Paths[0], "Meanwhile Charlie (1999)"), "Meanwhile Charlie (1999).mkv")
			written := make(chan error, 1)
			tmdb.meanwhile = func() {
				tx, err := h.pool.Begin(context.Background())
				if err != nil {
					written <- err
					return
				}
				var fileID int
				err = tx.QueryRow(context.Background(), `SELECT id FROM media_files WHERE file_path = $1`, path).Scan(&fileID)
				if err == nil {
					_, err = tx.Exec(context.Background(), tc.meanwhile, fileID, folder.ID)
				}
				if err != nil {
					_ = tx.Rollback(context.Background())
					written <- err
					return
				}
				if !tc.late {
					written <- tx.Commit(context.Background())
					return
				}
				go func() {
					h.waitForBlocked(t, 1)
					written <- tx.Commit(context.Background())
				}()
			}
			h.ingest(t, folder)
			if tmdb.meanwhile != nil {
				t.Fatal("the match never asked for metadata")
			}
			if err := <-written; err != nil {
				t.Fatal(err)
			}
			tc.check(t, h, folder, path)
		})
	}
}
