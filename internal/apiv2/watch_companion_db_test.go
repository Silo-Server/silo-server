package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/dialogue/companion"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

// countingTranscripts counts the reads of the transcript store, so a test can
// show that a refused request read nothing.
type countingTranscripts struct {
	dialogue.ReadStore
	reads int
}

func (c *countingTranscripts) Status(ctx context.Context, fileIDs []int, language string) (map[int]dialogue.Row, time.Time, error) {
	c.reads++
	return c.ReadStore.Status(ctx, fileIDs, language)
}

func (c *countingTranscripts) Payloads(ctx context.Context, fileIDs []int, language string,
	each func(fileID int, ident dialogue.Identity, src dialogue.Source, payload []byte) error,
) error {
	c.reads++
	return c.ReadStore.Payloads(ctx, fileIDs, language, each)
}

// newWatchCompanionHandler is the v2 handler over the real catalog and
// dialogue stores with the Watch Companion on.
func newWatchCompanionHandler(t *testing.T, pool *pgxpool.Pool, viewers *dialogueAccess, store dialogue.ReadStore, queue *dialogueQueue) http.Handler {
	t.Helper()
	itemRepo, episodeRepo, seasonRepo := catalogpkg.NewItemRepository(pool), catalogpkg.NewEpisodeRepository(pool), catalogpkg.NewSeasonRepository(pool)
	detailSvc := catalogpkg.NewDetailService(itemRepo, episodeRepo, seasonRepo, catalogpkg.NewPersonRepository(pool), scanner.NewFileRepository(pool))
	itemsH := handlers.NewItemsHandler(catalogpkg.NewBrowseRepository(pool), itemRepo, episodeRepo, seasonRepo, nil, nil, nil, detailSvc, nil)
	catalogH := handlers.NewCatalogResourceHandler(itemsH)
	lister := &dialogue.Lister{Reads: subtitles.NewPgRepository(pool, nil)}
	catalogH.SetWatchCompanion(companion.NewLines(dialogue.NewService(store, lister, queue), lister))
	deps, _ := catalogDeps(t)
	deps.CatalogAccess = viewers
	deps.CatalogItems = catalogH
	deps.WatchCompanion = catalogH
	deps.WatchCompanionEnabled = func() bool { return true }
	deps.CatalogSettings = scopedVersionSettings{}
	return newTestHandler(t, deps)
}

type watchLinesResponse struct {
	State string `json:"state"`
	Lines []struct {
		Text         string  `json:"text"`
		StartSeconds float64 `json:"start_seconds"`
	} `json:"lines"`
	Language string `json:"language"`
	Fallback bool   `json:"fallback"`
}

func decodeWatchLines(t *testing.T, rec *httptest.ResponseRecorder) watchLinesResponse {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body.String())
	}
	var out watchLinesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("body is not JSON: %v: %s", err, rec.Body.String())
	}
	return out
}

// TestWatchDialogueLinesDB is the access rule of "Just said": a file the
// viewer may not play under the item answers 404 before its transcript is
// read or queued, whatever hides it, and an allowed file answers the last
// three lines that ended in the 30 seconds before the playhead, a repeated
// line once. It drives the operation over Postgres with a real DetailService,
// handler, transcript store and lister, and a fake access seam that gives
// each profile its own filter.
func TestWatchDialogueLinesDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	fx := seedDialogueFixture(t, pool)
	store := &countingTranscripts{ReadStore: dialogue.NewStore(pool)}
	queue := &dialogueQueue{}
	h := newWatchCompanionHandler(t, pool, dialogueViewers(fx), store, queue)

	get := func(profile, id string, file int, at string) *httptest.ResponseRecorder {
		store.reads, queue.files = 0, nil
		return do(t, h, http.MethodGet, "/api/v2/watch/"+id+"/dialogue/lines?language=en&file_id="+strconv.Itoa(file)+"&at="+at, "",
			with(bearer(memberToken), "X-Profile-Id", profile))
	}
	requireRefusedUnread := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusNotFound {
			t.Fatalf("a refused request answered %d, want 404; body %s", rec.Code, rec.Body.String())
		}
		requireProblem(t, rec, TypeNotFound)
		if store.reads != 0 || len(queue.files) != 0 {
			t.Fatalf("a refused request made %d transcript reads and queued files %v, want none", store.reads, queue.files)
		}
	}

	t.Run("1 a version the profile may play answers", func(t *testing.T) {
		got := decodeWatchLines(t, get(dialogueP2, fx.episode, fx.v2, "10"))
		if got.State != "ready" || len(got.Lines) != 3 || got.Language != "en" || got.Fallback {
			t.Fatalf("answer = %+v, want ready with 3 lines in en and no fallback", got)
		}
	})

	t.Run("1b no language asked and none on the profile reads the file's English text and says it fell back", func(t *testing.T) {
		rec := do(t, h, http.MethodGet, "/api/v2/watch/"+fx.episode+"/dialogue/lines?file_id="+strconv.Itoa(fx.v2)+"&at=10", "",
			with(bearer(memberToken), "X-Profile-Id", dialogueP2))
		got := decodeWatchLines(t, rec)
		if got.State != "ready" || len(got.Lines) != 3 || got.Language != "en" || !got.Fallback {
			t.Fatalf("answer = %+v, want ready with 3 lines in en and the fallback named", got)
		}
	})

	t.Run("2 the quality ceiling hides a version", func(t *testing.T) {
		requireRefusedUnread(t, get(dialogueP2, fx.episode, fx.v3, "10"))
	})

	t.Run("3 the rating ceiling hides a title in a library the profile may read", func(t *testing.T) {
		requireRefusedUnread(t, get(dialogueP1, fx.s1, fx.f1, "10"))
	})

	t.Run("4 a file of another title is refused under an allowed item", func(t *testing.T) {
		requireRefusedUnread(t, get(dialogueP2, fx.episode, fx.f1, "10"))
	})

	t.Run("4b a denied library hides a version", func(t *testing.T) {
		requireRefusedUnread(t, get(dialogueP2, fx.episode, fx.v1, "10"))
	})

	t.Run("4c a probe-rejected version is refused for every profile", func(t *testing.T) {
		requireRefusedUnread(t, get(dialogueOwner, fx.episode, fx.v4, "10"))
	})

	// v2's transcript becomes seven lines. "Line two" repeats once, and "Old
	// line" ends 31 seconds before the first playhead.
	mustExec(t, pool, `DELETE FROM dialogue_transcripts WHERE media_file_id = $1`, fx.v2)
	at := func(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }
	fx.seedTranscript(t, fx.episode, fx.v2, []dialogue.Cue{
		{Start: at(55), End: at(60), Text: "Old line."},
		{Start: at(65), End: at(70), Text: "Line two."},
		{Start: at(71), End: at(73), Text: "Line two."},
		{Start: at(80), End: at(85), Text: "Line three."},
		{Start: at(94), End: at(100), Text: "Line four."},
		{Start: at(101), End: at(106), Text: "Line five."},
		{Start: at(107), End: at(108), Text: "Line six."},
	}, nil)
	texts := func(r watchLinesResponse) []string {
		out := make([]string, len(r.Lines))
		for i, l := range r.Lines {
			out[i] = l.Text
		}
		return out
	}

	t.Run("5 lines that ended in the 30 seconds before the playhead and a repeat once", func(t *testing.T) {
		got := decodeWatchLines(t, get(dialogueP2, fx.episode, fx.v2, "91"))
		if want := []string{"Line two.", "Line three."}; got.State != "ready" || !slices.Equal(texts(got), want) {
			t.Fatalf("lines at 91 s = %v (%s), want %v: Old line ended 31 s before, Line four is after the playhead, the repeat shows once",
				texts(got), got.State, want)
		}
		if got.Lines[0].StartSeconds != 65 {
			t.Fatalf("the repeated line starts at %v s, want 65, the first one's", got.Lines[0].StartSeconds)
		}
	})

	t.Run("6 no more than the last three lines", func(t *testing.T) {
		got := decodeWatchLines(t, get(dialogueP2, fx.episode, fx.v2, "110"))
		if want := []string{"Line four.", "Line five.", "Line six."}; !slices.Equal(texts(got), want) {
			t.Fatalf("lines at 110 s = %v, want %v", texts(got), want)
		}
	})

	t.Run("7 a file with no English text is read in its series' original language", func(t *testing.T) {
		mustExec(t, pool, `UPDATE media_items SET original_language = 'ja' WHERE content_id = $1`, fx.s2)
		mustExec(t, pool, `UPDATE media_files SET subtitle_tracks = $2::jsonb WHERE id = $1`, fx.v2, `[
			{"index":2,"container_track_id":"3","language":"eng","codec":"hdmv_pgs_subtitle"},
			{"index":3,"container_track_id":"4","language":"ara","codec":"subrip"},
			{"index":4,"container_track_id":"5","language":"jpn","codec":"subrip"}]`)
		if got := decodeWatchLines(t, get(dialogueP2, fx.episode, fx.v2, "10")); got.Language != "ja" || !got.Fallback {
			t.Fatalf("answer = %+v, want the Japanese text and the fallback named", got)
		}
	})
}

// TestWatchCompanionFollowsLiveSetting: watch_companion.enabled applies to a
// running server, and off refuses the reads rather than only hiding them.
func TestWatchCompanionFollowsLiveSetting(t *testing.T) {
	deps, _ := catalogDeps(t)
	on := false
	deps.WatchCompanionEnabled = func() bool { return on }
	deps.WatchCompanion = handlers.NewCatalogResourceHandler(nil)
	h := newTestHandler(t, deps)
	get := func(path string) *httptest.ResponseRecorder {
		return do(t, h, http.MethodGet, "/api/v2"+path, "", with(bearer(memberToken), "X-Profile-Id", dialogueP2))
	}
	for _, step := range []struct {
		on    bool
		state string
	}{{false, StateDisabled}, {true, StateAvailable}, {false, StateDisabled}} {
		on = step.on
		rec := get("/capabilities/watch-companion")
		var got struct {
			State string `json:"state"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.State != step.state {
			t.Fatalf("setting %v: state %q (%v), want %q; body %s", step.on, got.State, err, step.state, rec.Body.String())
		}
	}
	requireProblem(t, get("/watch/movie-1/dialogue/lines?file_id=1&at=10"), TypeCapabilityDisabled)
}
