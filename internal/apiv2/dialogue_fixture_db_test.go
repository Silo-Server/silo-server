package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

// The profiles the fake resolver knows: p-primary is P1 (a rating ceiling),
// p-kid is P2 (an allowed library and a quality ceiling), p-owner has no limit.
const (
	dialogueP1    = "p-primary"
	dialogueP2    = "p-kid"
	dialogueOwner = "p-owner"
)

// dialogueAccess gives each profile its own access filter and keeps the
// request's presentation options, as the production access seam does.
type dialogueAccess struct {
	filters map[string]catalogpkg.AccessFilter
}

func (a *dialogueAccess) ContextAccessFilter(ctx context.Context, opts handlers.AccessFilterOptions) (catalogpkg.AccessFilter, error) {
	profile := profileFrom(ctx)
	f := a.filters[profile]
	f.UserID, f.ProfileID = claimsFrom(ctx).UserID, profile
	f.PresentationLibraryID, f.ScopeFilesToLibrary = opts.PresentationLibraryID, opts.ScopeFilesToLibrary
	f.SeriesLibraryCoversEpisodes, f.SelectedFileID, f.DeviceID = opts.SeriesLibraryCoversEpisodes, opts.SelectedFileID, opts.DeviceID
	return f, nil
}

// scopedVersionSettings turns on catalog.scope_versions_to_library, so a
// library_id narrows the files a read lists.
type scopedVersionSettings struct{}

func (scopedVersionSettings) Get(_ context.Context, key string) (string, error) {
	if key == config.CatalogScopeVersionsToLibrarySettingKey {
		return "true", nil
	}
	return "", nil
}

// dialogueQueue records the files a read asks to have built, and refuses
// them with err when it is set (dialogue.ErrBusy stands for a full queue).
type dialogueQueue struct {
	files []int
	err   error
}

func (q *dialogueQueue) Enqueue(file *models.MediaFile, _ string, _ bool) error {
	q.files = append(q.files, file.ID)
	return q.err
}

type dialogueFixture struct {
	pool                                     *pgxpool.Pool
	s1, s2, episode                          string
	f1, v1, v2, v3, v4                       int
	libraryS1, libraryAllowed, libraryDenied int
}

// seedDialogueFixture builds the fixture: series S1 rated above P1's
// ceiling, and series S2 with one episode whose four versions are V1 in a
// library P2 is denied, V2 in an allowed library, V3 above P2's quality
// ceiling and V4 probe-rejected with a sidecar. Every file has an English text
// source; S1's file, V2, V3 and V4 have complete transcripts (V2's with one more
// cue) and V1 has none.
func seedDialogueFixture(t *testing.T, pool *pgxpool.Pool) dialogueFixture {
	t.Helper()
	ctx := context.Background()
	sfx := strconv.FormatInt(time.Now().UnixNano(), 10)
	fx := dialogueFixture{pool: pool, s1: "dlg-s1-" + sfx, s2: "dlg-s2-" + sfx, episode: "dlg-e-" + sfx}
	e1 := "dlg-e1-" + sfx
	fx.libraryS1 = seedLibrary(t, pool, "dlg-s1-lib-"+sfx)
	fx.libraryAllowed = seedLibrary(t, pool, "dlg-allowed-"+sfx)
	fx.libraryDenied = seedLibrary(t, pool, "dlg-denied-"+sfx)
	t.Cleanup(func() {
		mustExec(t, pool, `DELETE FROM media_files WHERE episode_id = ANY($1)`, []string{e1, fx.episode})
		mustExec(t, pool, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{fx.s1, fx.s2})
	})
	mustExec(t, pool, `INSERT INTO media_items (content_id, type, title, status, content_rating, content_rating_age) VALUES
		($1, 'series', 'Dialogue S1', 'matched', 'R', 17), ($2, 'series', 'Dialogue S2', 'matched', 'PG', 10)`, fx.s1, fx.s2)
	mustExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $3), ($2, $4), ($2, $5)`,
		fx.s1, fx.s2, fx.libraryS1, fx.libraryAllowed, fx.libraryDenied)
	seasons := catalogpkg.NewSeasonRepository(pool)
	for _, season := range []*models.Season{
		{ContentID: "dlg-s1-season-" + sfx, SeriesID: fx.s1, SeasonNumber: 1, Title: "Season 1"},
		{ContentID: "dlg-s2-season-" + sfx, SeriesID: fx.s2, SeasonNumber: 1, Title: "Season 1"},
	} {
		if err := seasons.Upsert(ctx, season); err != nil {
			t.Fatalf("seed season: %v", err)
		}
	}
	mustExec(t, pool, `INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title) VALUES
		($1, $3, $5, 1, 1, 'Pilot'), ($2, $4, $6, 1, 15, 'The One With the Break')`,
		e1, fx.episode, fx.s1, fx.s2, "dlg-s1-season-"+sfx, "dlg-s2-season-"+sfx)
	mustExec(t, pool, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $3), ($2, $4), ($2, $5)`,
		e1, fx.episode, fx.libraryS1, fx.libraryAllowed, fx.libraryDenied)

	track := `[{"index":0,"container_track_id":"3","language":"eng","codec":"subrip","forced":false,"default":false,"hearing_impaired":false,"external":false}]`
	sidecar := filepath.Join(t.TempDir(), "V4.en.srt")
	sidecarText := []byte("1\n00:00:01,000 --> 00:00:03,000\nTake in the line!\n")
	if err := os.WriteFile(sidecar, sidecarText, 0o600); err != nil {
		t.Fatal(err)
	}
	externals, err := json.Marshal([]models.ExternalSubtitle{{Path: sidecar, Language: "eng", Format: "srt"}})
	if err != nil {
		t.Fatal(err)
	}
	insert := func(folder int, episode, name, resolution, edition, tracks string, rejected bool) int {
		t.Helper()
		var id int
		err := pool.QueryRow(ctx, `
			INSERT INTO media_files (media_folder_id, file_path, episode_id, container, resolution, duration, file_size, file_hash,
			                         subtitle_tracks, external_subtitles, edition_key, probe_failed_at)
			VALUES ($1, $2, $3, 'mkv', $4, 1500, 4096, $5, $6::jsonb, $7::jsonb, $8, CASE WHEN $9 THEN now() END)
			RETURNING id`,
			folder, "/media/"+name+"-"+sfx+".mkv", episode, resolution, "hash-"+name, tracks,
			map[bool]string{true: string(externals), false: "[]"}[rejected], edition, rejected).Scan(&id)
		if err != nil {
			t.Fatalf("seed file %s: %v", name, err)
		}
		return id
	}
	fx.f1 = insert(fx.libraryS1, e1, "f1", "1080p", "", track, false)
	fx.v1 = insert(fx.libraryDenied, fx.episode, "v1", "1080p", "", track, false)
	fx.v2 = insert(fx.libraryAllowed, fx.episode, "v2", "1080p", "extended", track, false)
	fx.v3 = insert(fx.libraryAllowed, fx.episode, "v3", "2160p", "", track, false)
	fx.v4 = insert(fx.libraryAllowed, fx.episode, "v4", "1080p", "", "[]", true)

	fx.seedTranscripts(t, e1, sidecarText)
	return fx
}

// seedTranscripts stores the complete transcripts, each with the descriptor a
// read finds for the file now, so a row is current unless the test says
// otherwise. e1 is S1's episode; sidecarText is V4's sidecar.
func (fx dialogueFixture) seedTranscripts(t *testing.T, e1 string, sidecarText []byte) {
	t.Helper()
	once := []dialogue.Cue{
		{Start: time.Second, End: 3 * time.Second, Text: "So that's it, we're stranded?"},
		{Start: 3500 * time.Millisecond, End: 5 * time.Second, Text: "Take in the line!"},
		{Start: 5400 * time.Millisecond, End: 7 * time.Second, Text: "I can't believe you just said that."},
	}
	twice := append(slices.Clone(once), dialogue.Cue{Start: 60 * time.Second, End: 62 * time.Second, Text: "Take in the line, okay?"})
	fx.seedTranscript(t, e1, fx.f1, once, sidecarText)
	fx.seedTranscript(t, fx.episode, fx.v2, twice, sidecarText)
	fx.seedTranscript(t, fx.episode, fx.v3, once, sidecarText)
	fx.seedTranscript(t, fx.episode, fx.v4, once, sidecarText)
}

// seedTranscript stores a complete English transcript of cues for fileID, served
// under episode (or the movie of that ID), with the descriptor a read finds for the file now.
// sidecarText is the text of the file's sidecar, when its source is one.
func (fx dialogueFixture) seedTranscript(t *testing.T, episode string, fileID int, cues []dialogue.Cue, sidecarText []byte) {
	t.Helper()
	ctx := context.Background()
	store := dialogue.NewStore(fx.pool)
	lister := &dialogue.Lister{Reads: subtitles.NewPgRepository(fx.pool, nil)}
	files := scanner.NewFileRepository(fx.pool)
	list, err := files.GetByEpisodeID(ctx, episode)
	if err != nil {
		t.Fatal(err)
	}
	movieFiles, err := files.GetByContentID(ctx, episode)
	if err != nil {
		t.Fatal(err)
	}
	list = append(list, movieFiles...)
	i := slices.IndexFunc(list, func(f *models.MediaFile) bool { return f.ID == fileID })
	if i < 0 {
		t.Fatalf("file %d is not served under %s", fileID, episode)
	}
	file := list[i]
	candidates, err := lister.Candidates(ctx, []*models.MediaFile{file}, "en", nil)
	if err != nil {
		t.Fatal(err)
	}
	var refs []dialogue.SourceRef
	for _, c := range candidates[fileID] {
		refs = append(refs, c.Ref)
	}
	src := dialogue.Describe(refs, nil)
	if src.Chosen == nil {
		t.Fatalf("file %d has no English source", fileID)
	}
	if src.Chosen.Kind == dialogue.KindSidecar {
		src.Chosen.ContentHash = subtitles.ContentSHA256(sidecarText)
	}
	payload, err := dialogue.Encode(dialogue.Transcript{Cues: cues})
	if err != nil {
		t.Fatal(err)
	}
	key, ident := dialogue.Key{MediaFileID: fileID, Language: "en"}, dialogue.IdentityOf(file)
	if won, err := store.Claim(ctx, key, "seed", ident, src, time.Time{}); err != nil || !won {
		t.Fatalf("claim file %d: won %v, error %v", fileID, won, err)
	}
	if wrote, err := store.Complete(ctx, key, "seed", ident, src, payload, len(cues)); err != nil || !wrote {
		t.Fatalf("complete file %d: wrote %v, error %v", fileID, wrote, err)
	}
}

// dialogueViewers gives each profile of the fixture its own access filter:
// P1 may not see S1 (rated above its ceiling); P2 is denied V1's library and
// V3's quality; the owner has no limit.
func dialogueViewers(fx dialogueFixture) *dialogueAccess {
	return &dialogueAccess{filters: map[string]catalogpkg.AccessFilter{
		dialogueP1:    {MaturityLimits: maturityCeiling("PG")},
		dialogueP2:    {AllowedLibraryIDs: []int{fx.libraryAllowed}, MaxPlaybackQuality: "1080p"},
		dialogueOwner: {},
	}}
}

// maturityCeiling is a content-rating ceiling that hides titles rated above it.
func maturityCeiling(rating string) access.MaturityLimits {
	return access.MaturityLimits{MaxContentRating: rating}
}

// TestWatchDialogueLinesIsOffWithoutTheService pins the capability gate: with
// no dialogue service the read answers capability_disabled.
func TestWatchDialogueLinesIsOffWithoutTheService(t *testing.T) {
	deps, _ := catalogDeps(t)
	deps.CatalogAccess = dialogueViewers(dialogueFixture{})
	rec := do(t, newTestHandler(t, deps), http.MethodGet, "/api/v2/watch/series:any/dialogue/lines?file_id=1&at=10", "",
		with(bearer(memberToken), "X-Profile-Id", dialogueOwner))
	requireProblem(t, rec, TypeCapabilityDisabled)
}
