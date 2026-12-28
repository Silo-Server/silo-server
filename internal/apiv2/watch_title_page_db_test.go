package apiv2

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

const (
	// ownerStop is where the owner stopped in the third episode, in seconds.
	ownerStop = 1215.4
	// kidStop is where the capped profile stopped in the first episode, before
	// the first two minutes.
	kidStop = 60.0
	// pgAge is the age a PG title stands for in the rating ladder, which the
	// primary profile's PG ceiling admits.
	pgAge = 8
	// movieStop is where the owner stopped in the movie, in seconds, of movieLength.
	movieStop   = 3000.0
	movieLength = 5400
)

// titleWorld is a series of four episodes, the third in a 1080p and a 720p
// version, whose profiles have stopped in different places: the owner is at
// ownerStop in the third episode, in the 720p version it last played; the
// capped profile is at kidStop in the first; the primary profile has not
// started.
func titleWorld(t *testing.T, rating string, age int, options ...recapOption) (*recapWorld, recapSeries) {
	t.Helper()
	pool := viewerAccessTestPool(t)
	s := seedRecapSeries(t, pool, rating, age, plain, plain, []recapFile{{resolution: "1080p"}, {resolution: "720p"}}, plain)
	return newRecapWorld(t, pool, recapViewers(s.library), newRecapProvider(t), append([]recapOption{titleProfiles(t, s)}, options...)...), s
}

// titleStore is a user store holding the three profiles.
func titleStore(t *testing.T) userstore.UserStore {
	t.Helper()
	db, err := userdb.NewUserDB(filepath.Join(t.TempDir(), "user.db"), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.DB.SetMaxOpenConns(1)
	store := userdb.NewSQLiteUserStore(db.DB)
	for _, id := range []string{dialogueOwner, dialogueP1, dialogueP2} {
		if err := store.CreateProfile(context.Background(), userstore.Profile{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

// stopAt records that profile stopped at position seconds of item.
func stopAt(t *testing.T, store userstore.UserStore, profile, item string, position, duration float64) {
	t.Helper()
	if err := store.SetProgressAt(context.Background(), profile, item, position, duration, false, time.Now()); err != nil {
		t.Fatal(err)
	}
}

// titleProfiles gives the world a user store holding the three profiles'
// progress in s.
func titleProfiles(t *testing.T, s recapSeries) recapOption {
	t.Helper()
	store := titleStore(t)
	stopAt(t, store, dialogueOwner, s.episodes[2], ownerStop, 1500)
	hints := userstore.VersionHints{FileID: s.files[2][1], Resolution: "720p"}
	if err := store.UpdateProgressHints(context.Background(), dialogueOwner, s.episodes[2], hints); err != nil {
		t.Fatal(err)
	}
	stopAt(t, store, dialogueP2, s.episodes[0], kidStop, 1500)
	return func(w *recapWorld) { w.stores = singleStoreProvider{store: store} }
}

type titleTargetJSON struct {
	ContentID     string  `json:"content_id"`
	FileID        string  `json:"file_id"`
	ResumeSeconds float64 `json:"resume_seconds"`

	CatchUpSuggested bool `json:"catch_up_suggested"`
}

type titlePageJSON struct {
	Target *titleTargetJSON  `json:"target"`
	SoFar  *soFarSectionJSON `json:"so_far"`
}

// titlePageOf reads the title page of s for profile and checks that it names a
// target.
func (w *recapWorld) titlePageOf(profile string, s recapSeries) (titlePageJSON, titleTargetJSON) {
	w.t.Helper()
	page := decodeAs[titlePageJSON](w.t, w.get(profile, s.id+"/companion"), http.StatusOK)
	if page.Target == nil {
		w.t.Fatalf("the title page read by %s has no target", profile)
	}
	return page, *page.Target
}

// postTitle posts body to the recap operation of the title page of s.
func (w *recapWorld) postTitle(profile string, s recapSeries, body string) *httptest.ResponseRecorder {
	w.t.Helper()
	return do(w.t, w.h, http.MethodPost, "/api/v2/watch/"+s.id+"/companion/recaps", body, with(bearer(memberToken), "X-Profile-Id", profile))
}

// TestTheTitlePageTargetIsTheEpisodePlayStartsDB: the title page of a series
// targets the episode Play starts for the profile: the one the owner stopped in,
// the first one for a profile that has not started or stopped in it.
func TestTheTitlePageTargetIsTheEpisodePlayStartsDB(t *testing.T) {
	w, s := titleWorld(t, "PG", pgAge)

	if _, got := w.titlePageOf(dialogueOwner, s); got.ContentID != s.episodes[2] {
		t.Fatalf("the title page targets %s for the owner, who stopped in episode 3, want %s", got.ContentID, s.episodes[2])
	}
	for _, profile := range []string{dialogueP1, dialogueP2} {
		if _, got := w.titlePageOf(profile, s); got.ContentID != s.episodes[0] {
			t.Fatalf("the title page targets %s for %s, who has not moved past episode 1, want %s", got.ContentID, profile, s.episodes[0])
		}
	}
}

// TestTheTitlePageOffersToCatchUpAfterAWhileDB: the page offers to catch up a
// profile that started the series and has been away three days, not one that
// has not started or that watched another episode since.
func TestTheTitlePageOffersToCatchUpAfterAWhileDB(t *testing.T) {
	w, s := titleWorld(t, "PG", pgAge)
	store := w.stores.(singleStoreProvider).store
	watched := func(episode int, ago time.Duration) {
		t.Helper()
		if err := store.SetProgressAt(t.Context(), dialogueOwner, s.episodes[episode], ownerStop, 1500, false, time.Now().Add(-ago)); err != nil {
			t.Fatal(err)
		}
	}
	offered := func(profile string) bool {
		t.Helper()
		_, target := w.titlePageOf(profile, s)
		return target.CatchUpSuggested
	}
	if offered(dialogueP1) {
		t.Fatal("the page offers to catch up a profile that has not started")
	}
	if offered(dialogueOwner) {
		t.Fatal("the page offers to catch up a profile that just stopped")
	}
	watched(2, 4*24*time.Hour)
	if !offered(dialogueOwner) {
		t.Fatal("the page does not offer to catch up a profile away for four days")
	}
	watched(0, time.Hour)
	if offered(dialogueOwner) {
		t.Fatal("the page offers to catch up a profile that watched another episode an hour ago")
	}
}

// TestAnEpisodePageOffersToCatchUpWhereTheProfileIsDB: the page of an episode
// offers to catch up a profile that is at that episode, because it finished the
// one before or stopped in this one, and not on the page of a later episode or
// one it finished.
func TestAnEpisodePageOffersToCatchUpWhereTheProfileIsDB(t *testing.T) {
	w, s := titleWorld(t, "PG", pgAge)
	store := w.stores.(singleStoreProvider).store
	ago := time.Now().Add(-4 * 24 * time.Hour)
	progress := func(episode int, position float64, completed bool) {
		t.Helper()
		if err := store.SetProgressAt(t.Context(), dialogueP1, s.episodes[episode], position, 1500, completed, ago); err != nil {
			t.Fatal(err)
		}
	}
	offered := func() [4]bool {
		t.Helper()
		var out [4]bool
		for i := range out {
			page := decodeAs[titlePageJSON](t, w.get(dialogueP1, s.episodes[i]+"/companion"), http.StatusOK)
			if page.Target == nil {
				t.Fatalf("the page of episode %d has no target", i+1)
			}
			out[i] = page.Target.CatchUpSuggested
		}
		return out
	}
	progress(0, 0, true)
	progress(1, 0, true)
	if got, want := offered(), [4]bool{false, false, true, false}; got != want {
		t.Fatalf("offers on episodes 1 to 4 after finishing 2 = %v, want only the next one", got)
	}
	progress(3, ownerStop, false)
	if got, want := offered(), [4]bool{false, false, true, true}; got != want {
		t.Fatalf("offers on episodes 1 to 4 after also stopping in 4 = %v, want 3 and 4", got)
	}
}

// TestTheTitlePageTargetIsTheVersionPlayStartsDB: the title page targets the
// version the owner last played, the 720p file, where the default of its
// episode is the 1080p one, and the only file of an episode for a profile with
// no remembered version.
func TestTheTitlePageTargetIsTheVersionPlayStartsDB(t *testing.T) {
	w, s := titleWorld(t, "PG", pgAge)

	if _, got := w.titlePageOf(dialogueOwner, s); got.FileID != strconv.Itoa(s.files[2][1]) {
		t.Fatalf("the title page targets file %s for the owner, who last played the 720p version, want %d and not the 1080p default %d",
			got.FileID, s.files[2][1], s.files[2][0])
	}
	if _, got := w.titlePageOf(dialogueP1, s); got.FileID != strconv.Itoa(s.files[0][0]) {
		t.Fatalf("the title page targets file %s for a profile with no remembered version, want the file of episode 1, %d", got.FileID, s.files[0][0])
	}
}

// TestTheTitlePageTargetResumesWhereTheProfileStoppedDB: the target carries the
// profile's resume point in the version it names, and the So far section reads
// up to it.
func TestTheTitlePageTargetResumesWhereTheProfileStoppedDB(t *testing.T) {
	w, s := titleWorld(t, "PG", pgAge)
	w.readyCues(s, 2, 1, []dialogue.Cue{{Start: secondsAt(1190), End: secondsAt(1192), Text: "A line before the stop."}})

	page, got := w.titlePageOf(dialogueOwner, s)
	if got.ResumeSeconds != ownerStop {
		t.Fatalf("the title page's resume_seconds is %v for the owner, want the stop at %v", got.ResumeSeconds, ownerStop)
	}
	if page.SoFar == nil || page.SoFar.State != "not_started" {
		t.Fatalf("the title page's so_far is %+v for a profile 20 minutes in, want a section not started", page.SoFar)
	}

	// The start chip stays away for 12 hours after the episode before was finished.
	// A partial rewatch since moves that episode's progress, not when it was finished.
	ctx := context.Background()
	store, err := w.stores.ForUser(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	finish := func(ago time.Duration) {
		t.Helper()
		if _, err := userstore.AddVisibleHistory(ctx, store, userstore.WatchHistoryEntry{
			ProfileID: dialogueOwner, MediaItemID: s.episodes[1], Completed: true,
			WatchedAt: time.Now().Add(-ago).UTC().Format(time.RFC3339),
		}); err != nil {
			t.Fatal(err)
		}
	}
	chipHidden := func() bool {
		t.Helper()
		return decodeAs[struct {
			ChipHidden bool `json:"chip_hidden"`
		}](t, w.companion(dialogueOwner, s.episodes[2], s.files[2][0]), http.StatusOK).ChipHidden
	}
	finish(30 * 24 * time.Hour)
	stopAt(t, store, dialogueOwner, s.episodes[1], 300, 1500)
	if chipHidden() {
		t.Fatal("the start chip hides for a partial rewatch of an episode finished a month ago")
	}
	finish(time.Hour)
	if !chipHidden() {
		t.Fatal("the start chip shows an hour after the episode before was finished")
	}
}

// TestTheTitlePageHasNoSoFarBeforeTwoMinutesDB: a profile that stopped before
// the first two minutes, or has not started, reads the title page with its
// target and no So far section, where the same point named by a player is a 422.
// A library that is off answers the same.
func TestTheTitlePageHasNoSoFarBeforeTwoMinutesDB(t *testing.T) {
	w, s := titleWorld(t, "PG", pgAge)

	for _, on := range []bool{true, false} {
		w.setLibrary(s.library, on)
		for profile, resume := range map[string]float64{dialogueP2: kidStop, dialogueP1: 0} {
			page, got := w.titlePageOf(profile, s)
			if got.ResumeSeconds != resume {
				t.Fatalf("the title page's resume_seconds is %v for %s, want %v", got.ResumeSeconds, profile, resume)
			}
			if page.SoFar != nil {
				t.Fatalf("with the library on = %v, the title page has so_far %+v for %s, who stopped at %v, want none", on, page.SoFar, profile, resume)
			}
		}
	}
}

// TestTheTitlePageDropsAVersionTheAccessRuleDropsDB: the version Play starts
// for the owner was rejected by the probe, which Play's resolver does not
// check, so the title page answers 404 on both operations, not the episode's
// other version, with nothing read, queued, claimed or sent.
func TestTheTitlePageDropsAVersionTheAccessRuleDropsDB(t *testing.T) {
	w, s := titleWorld(t, "PG", pgAge)
	if _, got := w.titlePageOf(dialogueOwner, s); got.FileID != strconv.Itoa(s.files[2][1]) {
		t.Fatalf("the title page targets file %s before the probe rejects it, want %d", got.FileID, s.files[2][1])
	}
	w.reads.n.Store(0)
	mustExec(t, w.pool, `UPDATE media_files SET probe_failed_at = now() WHERE id = $1`, s.files[2][1])

	requireProblem(t, w.get(dialogueOwner, s.id+"/companion"), TypeNotFound)
	requireProblem(t, w.postTitle(dialogueOwner, s, `{"kind":"previously"}`), TypeNotFound)
	w.requireUntouched(s)
}

// TestATitlePageOfATitleAboveTheRatingCeilingIsNotFoundDB: a profile whose
// rating ceiling hides the series gets 404 on both operations of its title page,
// before a recap row, a provider request or a limiter call.
func TestATitlePageOfATitleAboveTheRatingCeilingIsNotFoundDB(t *testing.T) {
	w, s := titleWorld(t, "R", 17)
	if _, got := w.titlePageOf(dialogueOwner, s); got.ContentID != s.episodes[2] {
		t.Fatalf("the unrestricted profile's title page targets %s, want %s", got.ContentID, s.episodes[2])
	}
	w.reads.n.Store(0)

	requireProblem(t, w.get(dialogueP1, s.id+"/companion"), TypeNotFound)
	requireProblem(t, w.postTitle(dialogueP1, s, `{"kind":"previously"}`), TypeNotFound)
	w.requireUntouched(s)
	if keys, _ := w.limiter.calls(); len(keys) != 0 {
		t.Fatalf("the limiter was asked %v before the access rule refused", keys)
	}
}

// namedTitlePage reads the title page of s for profile with file named as the
// version the page will play.
func (w *recapWorld) namedTitlePage(profile string, s recapSeries, file int) *httptest.ResponseRecorder {
	w.t.Helper()
	return w.get(profile, fmt.Sprintf("%s/companion?file_id=%d&title_page=true", s.id, file))
}

// namedPost posts a recap request of the title page of s that names file.
func (w *recapWorld) namedPost(profile string, s recapSeries, kind string, file int) *httptest.ResponseRecorder {
	w.t.Helper()
	return w.postTitle(profile, s, fmt.Sprintf(`{"kind":%q,"file_id":%q}`, kind, strconv.Itoa(file)))
}

// TestATitlePageNamesTheVersionItWillPlayDB: the owner's Play starts the 720p
// version, but the page names the 1080p one of the same episode. The read
// targets that file at the owner's own resume point, and a So far request that
// names it again writes the recap of that file at the resume point, with no row
// for the 720p version.
func TestATitlePageNamesTheVersionItWillPlayDB(t *testing.T) {
	w, s := titleWorld(t, "PG", pgAge)
	named, played := s.files[2][0], s.files[2][1]
	w.readyCues(s, 2, 0, []dialogue.Cue{{Start: secondsAt(1190), End: secondsAt(1192), Text: "A line before the stop."}})

	page := decodeAs[titlePageJSON](t, w.namedTitlePage(dialogueOwner, s, named), http.StatusOK)
	want := titleTargetJSON{ContentID: s.episodes[2], FileID: strconv.Itoa(named), ResumeSeconds: ownerStop}
	if page.Target == nil || *page.Target != want {
		t.Fatalf("the title page that names file %d targets %+v, want %+v: the named version, the owner's own resume point", named, page.Target, want)
	}
	if page.SoFar == nil {
		t.Fatalf("the title page that names a version has no so_far at the resume point %v", ownerStop)
	}

	requireAccepted(t, w.namedPost(dialogueOwner, s, "so_far", named))
	w.awaitSoFar(named, 1200)
	if points := w.soFarPoints(played); len(points) != 0 {
		t.Fatalf("So far rows of the version Play starts = %v, want none: the request named the other version", points)
	}
}

// TestATitlePageNamingAFileThatIsNotItsToPlayIsNotFoundDB: a title page that
// names a file of another episode of the series, a file of another title, or a
// version the probe rejected answers 404 on both operations, with nothing read,
// queued, claimed, limited or sent.
func TestATitlePageNamingAFileThatIsNotItsToPlayIsNotFoundDB(t *testing.T) {
	w, s := titleWorld(t, "PG", pgAge)
	other := seedRecapSeries(t, w.pool, "PG", pgAge, plain)
	mustExec(t, w.pool, `UPDATE media_files SET probe_failed_at = now() WHERE id = $1`, s.files[2][0])

	for name, file := range map[string]int{
		"a file of another episode of the series": s.files[0][0],
		"a file of another title":                 other.files[0][0],
		"a version the probe rejected":            s.files[2][0],
	} {
		t.Run(name, func(t *testing.T) {
			w.reads.n.Store(0)
			requireProblem(t, w.namedTitlePage(dialogueOwner, s, file), TypeNotFound)
			requireProblem(t, w.namedPost(dialogueOwner, s, "previously", file), TypeNotFound)
			w.requireUntouched(s)
			if keys, _ := w.limiter.calls(); len(keys) != 0 {
				t.Fatalf("the limiter was asked %v before the access rule refused", keys)
			}
		})
	}
}

// TestATitlePageRecapRequestCannotNameAPointDB: a So far request with no
// playback attempt that names a position answers 422 at body.at_seconds, with
// nothing read, claimed, queued or sent.
func TestATitlePageRecapRequestCannotNameAPointDB(t *testing.T) {
	w, s := titleWorld(t, "PG", pgAge)

	doc := requireProblem(t, w.postTitle(dialogueOwner, s, `{"kind":"so_far","at_seconds":1215}`), TypeValidationFailed)
	requireProblemAt(t, doc, locationBodyAtSeconds, codeInvalid)
	w.requireUntouched(s)
}

// TestATitlePageSoFarRequestBeforeTwoMinutesIsRefusedDB: a So far request with
// no playback attempt from a profile whose resume point is before the first two
// minutes answers 422 at body.kind, with nothing read, claimed, queued or sent.
func TestATitlePageSoFarRequestBeforeTwoMinutesIsRefusedDB(t *testing.T) {
	w, s := titleWorld(t, "PG", pgAge)

	doc := requireProblem(t, w.postTitle(dialogueP2, s, `{"kind":"so_far"}`), TypeValidationFailed)
	requireProblemAt(t, doc, "body.kind", codeOutOfRange)
	w.requireUntouched(s)
}

// TestATitlePageRecapIsWrittenForTheTargetDB: a "Previously on" request with no
// playback attempt writes the recap of the episode Play starts for the owner.
func TestATitlePageRecapIsWrittenForTheTargetDB(t *testing.T) {
	w, s := titleWorld(t, "PG", pgAge)
	w.ready(s, 0, 0)
	w.ready(s, 1, 0)

	requireAccepted(t, w.postTitle(dialogueOwner, s, `{"kind":"previously"}`))
	recapWait(t, "the recap of the owner's episode to complete", func() bool { return w.recapStatus(s.episodes[2]) == "complete" })
}

// TestATitlePageSoFarIsWrittenAtTheResumePointDB: a So far request with no
// playback attempt writes the recap of the version Play starts for the owner,
// at the resume point rounded down to 30 seconds.
func TestATitlePageSoFarIsWrittenAtTheResumePointDB(t *testing.T) {
	w, s := titleWorld(t, "PG", pgAge)
	w.readyCues(s, 2, 1, []dialogue.Cue{{Start: secondsAt(1190), End: secondsAt(1192), Text: "A line before the stop."}})
	file := s.files[2][1]

	requireAccepted(t, w.postTitle(dialogueOwner, s, `{"kind":"so_far"}`))
	w.awaitSoFar(file, 1200)
	if points := w.soFarPoints(s.files[2][0]); len(points) != 0 {
		t.Fatalf("So far rows of the episode's other version = %v, want none", points)
	}
}

// TestAnAttemptRequestMustNameItsFileDB: a recap request that carries a
// playback attempt but names no file answers 422 at body.file_id, with nothing
// read, claimed, queued or sent.
func TestAnAttemptRequestMustNameItsFileDB(t *testing.T) {
	w, s := titleWorld(t, "PG", pgAge)
	attempt := w.attempt(dialogueOwner, s.files[2][1], nil)

	doc := requireProblem(t, w.postTitle(dialogueOwner, s, fmt.Sprintf(`{"kind":"previously","playback_attempt_id":%q}`, attempt)), TypeValidationFailed)
	requireProblemAt(t, doc, "body.file_id", codeRequired)
	w.requireUntouched(s)
}

// preparedFiles stands in for the probe repair and the chapter thumbnail queue
// of a watch detail and counts what each is asked to prepare.
type preparedFiles struct {
	probed, queued atomic.Int64
}

func (p *preparedFiles) EnsureProbeOnly(_ context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	p.probed.Add(1)
	return file, nil
}

func (p *preparedFiles) EnsureCopySafetyCached(_ context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	p.probed.Add(1)
	return file, nil
}

func (p *preparedFiles) QueueFileIDs(_ context.Context, fileIDs []int) {
	p.queued.Add(int64(len(fileIDs)))
}

func (p *preparedFiles) QueuePriorityFileIDs(context.Context, []int) {}

func (p *preparedFiles) QueuePriorityFileAtPosition(context.Context, int, float64) {}

// TestTheTitlePageReadsPlayWithoutPreparingFilesDB: reading the title page, on
// every view, repairs no probe and queues no chapter thumbnail, which Play's
// own read of the watch detail does.
func TestTheTitlePageReadsPlayWithoutPreparingFilesDB(t *testing.T) {
	var prepared preparedFiles
	w, s := titleWorld(t, "PG", pgAge, func(w *recapWorld) {
		w.detail = func(d *catalogpkg.DetailService) {
			d.SetProbeEnsurer(&prepared)
			d.SetChapterThumbnailQueuer(&prepared)
		}
	})

	if _, got := w.titlePageOf(dialogueOwner, s); got.ContentID != s.episodes[2] {
		t.Fatalf("the title page targets %s for the owner, want %s", got.ContentID, s.episodes[2])
	}
	if probed, queued := prepared.probed.Load(), prepared.queued.Load(); probed != 0 || queued != 0 {
		t.Fatalf("the title page sent %d files to the probe repair and queued %d for chapter thumbnails, want none", probed, queued)
	}
}

// seedRecapMovie is a movie of one 1080p file with an embedded English track, in
// a library opted in to the Watch Companion. Its recapSeries holds the movie as
// its one episode, so the recap helpers address it the way they address one.
func seedRecapMovie(t *testing.T, pool *pgxpool.Pool, rating string, age int) recapSeries {
	t.Helper()
	sfx := strconv.FormatInt(time.Now().UnixNano(), 10) + "-" + strconv.FormatInt(recapSeq.Add(1), 10)
	m := recapSeries{id: "rcp-m-" + sfx, library: seedLibrary(t, pool, "rcp-mlib-"+sfx), sidecars: map[int]string{}}
	mustExec(t, pool, `UPDATE media_folders SET dialogue_processing_enabled = true WHERE id = $1`, m.library)
	t.Cleanup(func() {
		mustExec(t, pool, `DELETE FROM media_files WHERE content_id = $1`, m.id)
		mustExec(t, pool, `DELETE FROM media_items WHERE content_id = $1`, m.id)
	})
	mustExec(t, pool, `INSERT INTO media_items (content_id, type, title, status, content_rating, content_rating_age) VALUES ($1, 'movie', 'Recap Movie', 'matched', $2, $3)`,
		m.id, rating, age)
	mustExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, m.id, m.library)
	var file int
	if err := pool.QueryRow(context.Background(), `
		INSERT INTO media_files (media_folder_id, file_path, content_id, container, resolution, duration, file_size, file_hash,
		                         subtitle_tracks, external_subtitles, edition_key)
		VALUES ($1, $2, $3, 'mkv', '1080p', $4, 4096, $5, $6::jsonb, '[]'::jsonb, '')
		RETURNING id`,
		m.library, "/media/rcp-"+sfx+"-movie.mkv", m.id, movieLength, "hash-"+sfx, recapTrack(plain[0])).Scan(&file); err != nil {
		t.Fatalf("seed movie file: %v", err)
	}
	m.episodes, m.files = []string{m.id}, [][]int{{file}}
	return m
}

// movieWorld is a movie the owner stopped in at movieStop, with the transcript of
// its file ready.
func movieWorld(t *testing.T, options ...recapOption) (*recapWorld, recapSeries) {
	t.Helper()
	pool := viewerAccessTestPool(t)
	m := seedRecapMovie(t, pool, "PG", pgAge)
	store := titleStore(t)
	stopAt(t, store, dialogueOwner, m.id, movieStop, movieLength)
	stores := func(w *recapWorld) { w.stores = singleStoreProvider{store: store} }
	w := newRecapWorld(t, pool, recapViewers(m.library), newRecapProvider(t), append([]recapOption{stores}, options...)...)
	w.readyCues(m, 0, 0, []dialogue.Cue{{Start: secondsAt(2990), End: secondsAt(2992), Text: "A line before the stop."}})
	return w, m
}

// TestAMovieTitlePageTargetIsTheFilePlayStartsDB: the title page of a movie
// targets the movie, its file and the owner's resume point, and reads it
// without repairing a probe or queueing a chapter thumbnail.
func TestAMovieTitlePageTargetIsTheFilePlayStartsDB(t *testing.T) {
	var prepared preparedFiles
	w, m := movieWorld(t, func(w *recapWorld) {
		w.detail = func(d *catalogpkg.DetailService) {
			d.SetProbeEnsurer(&prepared)
			d.SetChapterThumbnailQueuer(&prepared)
		}
	})

	_, got := w.titlePageOf(dialogueOwner, m)
	if got.ContentID != m.id || got.FileID != strconv.Itoa(m.files[0][0]) {
		t.Fatalf("the movie title page targets %s file %s, want the movie %s and its file %d", got.ContentID, got.FileID, m.id, m.files[0][0])
	}
	if got.ResumeSeconds != movieStop {
		t.Fatalf("the movie title page's resume_seconds is %v for the owner, want the stop at %v", got.ResumeSeconds, movieStop)
	}
	if probed, queued := prepared.probed.Load(), prepared.queued.Load(); probed != 0 || queued != 0 {
		t.Fatalf("the movie title page sent %d files to the probe repair and queued %d for chapter thumbnails, want none", probed, queued)
	}
}

func TestAMovieTitlePageWithoutTextSubtitlesDB(t *testing.T) {
	w, m := movieWorld(t)
	file := m.files[0][0]
	// The file lost its text track after the transcript was built.
	mustExec(t, w.pool, `UPDATE media_files SET subtitle_tracks = '[]' WHERE id = $1`, file)

	page := decodeAs[WatchCompanionBody](t, w.get(dialogueOwner, m.id+"/companion"), http.StatusOK)
	if got := page.SoFar; got == nil || got.State != "empty" || got.Reason != "no_subtitles" {
		t.Errorf("title page So far = %+v, want empty for missing subtitles", got)
	}
	got := decodeAs[WatchRecapSection](t, w.postTitle(dialogueOwner, m, `{"kind":"so_far"}`), http.StatusOK)
	if got.State != "empty" || got.Reason != "no_subtitles" {
		t.Errorf("requested So far = %+v, want empty for missing subtitles", got)
	}
	if points := w.soFarPoints(file); len(points) != 0 {
		t.Errorf("So far rows = %v, want no job or cooldown", points)
	}
}

// TestAMovieTitlePageSoFarIsWrittenAtTheResumePointDB: a So far request with no
// playback attempt on a movie writes the recap of its file at the owner's resume
// point with one provider call.
func TestAMovieTitlePageSoFarIsWrittenAtTheResumePointDB(t *testing.T) {
	w, m := movieWorld(t)
	file := m.files[0][0]

	requireAccepted(t, w.postTitle(dialogueOwner, m, `{"kind":"so_far"}`))
	w.awaitSoFar(file, 3000)
	if got := w.provider.count(); got != 1 {
		t.Fatalf("the provider received %d requests for one movie pause, want 1", got)
	}
}

// TestASplitTitlePageHasNoResumePointDB: the resume point of a two-part movie
// is on the whole movie, so the title page of its second part names no resume
// point and no So far section, and a So far request is refused with nothing
// read or sent. With only that part left, the saved row's point inside it says
// the same.
func TestASplitTitlePageHasNoResumePointDB(t *testing.T) {
	for _, tc := range []struct {
		name  string
		total int
	}{
		{"both parts are there", 2},
		{"only the saved part is left", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, m := movieWorld(t)
			file := m.files[0][0]
			if _, err := w.pool.Exec(t.Context(), `UPDATE media_files SET presentation_kind = 'multipart_movie',
				presentation_group_key = 'cd', presentation_part_index = 2, presentation_part_total = $2 WHERE id = $1`, file, tc.total); err != nil {
				t.Fatal(err)
			}
			if tc.total == 0 {
				// A play of the part saved the whole movie's point and the one inside the part.
				inPart := 35.0
				store := w.stores.(singleStoreProvider).store
				if _, _, err := userstore.CommitPlaybackStop(t.Context(), store, userstore.PlaybackStopWrite{
					Entry: userstore.WatchHistoryEntry{ID: uuid.NewString(), ProfileID: dialogueOwner, MediaItemID: m.id,
						WatchedAt: time.Now().UTC().Format(time.RFC3339), DurationSeconds: movieLength, Source: userstore.WatchHistorySourcePlayback},
					ReplayUntil: time.Now().Add(time.Hour), PositionSeconds: movieStop,
					Hints: userstore.VersionHints{FileID: file, FilePositionSeconds: &inPart},
				}); err != nil {
					t.Fatal(err)
				}
			}

			page, got := w.titlePageOf(dialogueOwner, m)
			if got.ResumeSeconds != 0 || page.SoFar != nil {
				t.Fatalf("the split movie's title page reads resume_seconds %v and so_far %+v, want none of either", got.ResumeSeconds, page.SoFar)
			}
			doc := requireProblem(t, w.postTitle(dialogueOwner, m, `{"kind":"so_far"}`), TypeValidationFailed)
			requireProblemAt(t, doc, "body.kind", codeOutOfRange)
			w.requireUntouched(m)
		})
	}
}

// addMovieVersion stores a second file of the movie m, a 2160p cut of its own
// edition, and returns its ID.
func addMovieVersion(t *testing.T, pool *pgxpool.Pool, m recapSeries) int {
	t.Helper()
	var file int
	if err := pool.QueryRow(context.Background(), `
		INSERT INTO media_files (media_folder_id, file_path, content_id, container, resolution, duration, file_size, file_hash,
		                         subtitle_tracks, external_subtitles, edition_key)
		VALUES ($1, $2, $3, 'mkv', '2160p', $4, 4096, $5, $6::jsonb, '[]'::jsonb, 'directors')
		RETURNING id`,
		m.library, "/media/"+m.id+"-directors.mkv", m.id, movieLength, "hash-"+m.id+"-directors", recapTrack(plain[0])).Scan(&file); err != nil {
		t.Fatalf("seed second cut: %v", err)
	}
	return file
}

// TestAMovieTitlePageNamesItsCutDB: the movie page names the director's cut,
// not the file Play starts. The read targets that cut at the owner's resume
// point, and a So far request that names it writes the recap of that cut.
func TestAMovieTitlePageNamesItsCutDB(t *testing.T) {
	w, m := movieWorld(t)
	cut := addMovieVersion(t, w.pool, m)
	dialogueFixture{pool: w.pool}.seedTranscript(t, m.episodes[0], cut,
		[]dialogue.Cue{{Start: secondsAt(2990), End: secondsAt(2992), Text: "A line of the other cut."}}, nil)

	page := decodeAs[titlePageJSON](t, w.namedTitlePage(dialogueOwner, m, cut), http.StatusOK)
	want := titleTargetJSON{ContentID: m.id, FileID: strconv.Itoa(cut), ResumeSeconds: movieStop}
	if page.Target == nil || *page.Target != want {
		t.Fatalf("the movie page that names the cut %d targets %+v, want %+v", cut, page.Target, want)
	}

	requireAccepted(t, w.namedPost(dialogueOwner, m, "so_far", cut))
	w.awaitSoFar(cut, 3000)
	if points := w.soFarPoints(m.files[0][0]); len(points) != 0 {
		t.Fatalf("So far rows of the file Play starts = %v, want none: the request named the cut", points)
	}
}

// TestATitlePageReadCannotNameAPointDB: a title-page read that names a position,
// with no file or with a named version, answers 422 at query.at, with nothing
// read, claimed, queued or sent.
func TestATitlePageReadCannotNameAPointDB(t *testing.T) {
	w, s := titleWorld(t, "PG", pgAge)

	for name, path := range map[string]string{
		"no file":         s.id + "/companion?at=1215",
		"a named version": fmt.Sprintf("%s/companion?file_id=%d&title_page=true&at=1215", s.id, s.files[2][0]),
	} {
		t.Run(name, func(t *testing.T) {
			doc := requireProblem(t, w.get(dialogueOwner, path), TypeValidationFailed)
			requireProblemAt(t, doc, locationQueryAt, codeInvalid)
			w.requireUntouched(s)
		})
	}
}
