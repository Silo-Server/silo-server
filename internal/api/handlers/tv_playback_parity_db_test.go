package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// parityFile is one media file of the parity matrix: of a movie (Item), of
// an episode (Episode, with Item whatever title the file names) or of an
// extra (Extra).
type parityFile struct {
	Item, Episode, Extra string
	Folder               int
	Resolution           string
	Missing              bool
}

// parityFixture seeds a catalog whose files differ in exactly the things the
// access rules read, and puts every file on one TV channel's timeline.
type parityFixture struct {
	t      *testing.T
	pool   *pgxpool.Pool
	prefix string
	// names and files are parallel: a label and the file's id.
	names []string
	files []int
	// extras are the files linked to an extra.
	extras map[int]bool
}

func (f *parityFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

func (f *parityFixture) library(name string, enabled bool) int {
	f.t.Helper()
	var id int
	if err := f.pool.QueryRow(context.Background(),
		`INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, $2) RETURNING id`, f.prefix+name, enabled).Scan(&id); err != nil {
		f.t.Fatalf("seed library: %v", err)
	}
	f.t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, id) })
	return id
}

// item seeds a movie or series in libraries and returns its content id. An
// age or advisory of 0 is stored as none.
func (f *parityFixture) item(name, kind string, age, advisory int, libraries ...int) string {
	f.t.Helper()
	id := f.prefix + name
	f.exec(`INSERT INTO media_items (content_id, type, title, content_rating_age, advisory_age)
		VALUES ($1, $2, $1, NULLIF($3, 0), NULLIF($4, 0))`, id, kind, age, advisory)
	f.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT $1, unnest($2::int[])`, id, libraries)
	return id
}

func (f *parityFixture) file(name string, seed parityFile) {
	f.t.Helper()
	var id int
	err := f.pool.QueryRow(context.Background(), `
		INSERT INTO media_files (content_id, episode_id, extra_id, media_folder_id, file_path, file_size, duration, resolution, missing_since)
		VALUES (NULLIF($1, ''), NULLIF($2, ''), NULLIF($3, ''), $4, $5 || nextval(pg_get_serial_sequence('media_files', 'id')),
			1, 3600, NULLIF($6, ''), CASE WHEN $7 THEN now() END)
		RETURNING id`,
		seed.Item, seed.Episode, seed.Extra, seed.Folder, "/"+f.prefix, seed.Resolution, seed.Missing).Scan(&id)
	if err != nil {
		f.t.Fatalf("seed file %q: %v", name, err)
	}
	f.names, f.files = append(f.names, name), append(f.files, id)
	if seed.Extra != "" {
		f.extras[id] = true
	}
}

// seed fills the catalog and returns the two libraries scopes name, the
// titles allowances name, and the files nobody may play.
func (f *parityFixture) seed() (main, other int, titles map[string]string, never []string) {
	f.t.Helper()
	main, other = f.library("main", true), f.library("other", true)
	off := f.library("off", false)
	open := f.item("open", "movie", 8, 7, main)
	mature := f.item("mature", "movie", 17, 7, main)
	show, kids := f.item("show", "series", 17, 7, main), f.item("kids", "series", 8, 7, main)
	away := f.item("away", "series", 8, 7, other)
	elsewhere := f.item("mature-elsewhere", "movie", 17, 7, other)
	f.exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		SELECT s || '-e' || n, s, 1, n, 'Episode' FROM unnest($1::text[]) s, generate_series(1, 4) n`, []string{show, kids, away})
	f.exec(`INSERT INTO media_extras (content_id, parent_id, kind) SELECT p || '-extra', p, 'trailer' FROM unnest($1::text[]) p`,
		[]string{open, mature})

	for name, seed := range map[string]parityFile{
		"open":                                {Item: open, Folder: main},
		"title and file in the other library": {Item: f.item("elsewhere", "movie", 8, 7, other), Folder: other},
		"mature title in the other library":   {Item: elsewhere, Folder: other},
		"title in main, file in the other":    {Item: f.item("split", "movie", 8, 7, main), Folder: other},
		"title in the other, file in main":    {Item: f.item("split-back", "movie", 8, 7, other), Folder: main},
		"title in both, file in main":         {Item: f.item("both", "movie", 8, 7, main, other), Folder: main},
		"title in both, file in the other":    {Item: f.item("both-back", "movie", 8, 7, main, other), Folder: other},
		"title in no library":                 {Item: f.item("orphan", "movie", 8, 7), Folder: main},
		"title in a disabled library":         {Item: f.item("off", "movie", 8, 7, off), Folder: off},
		"mature":                              {Item: mature, Folder: main},
		"unrated":                             {Item: f.item("unrated", "movie", 0, 7, main), Folder: main},
		"unrecognized rating":                 {Item: f.item("odd", "movie", access.UnrecognizedRatingAge, 7, main), Folder: main},
		"no advisory age":                     {Item: f.item("unadvised", "movie", 8, 0, main), Folder: main},
		"advisory age 16":                     {Item: f.item("advised", "movie", 8, 16, main), Folder: main},
		"480p":                                {Item: open, Folder: main, Resolution: "480p"},
		"1080p":                               {Item: open, Folder: main, Resolution: "1080p"},
		"1440p as text":                       {Item: open, Folder: main, Resolution: "1440p"},
		"2160p":                               {Item: open, Folder: main, Resolution: "2160p"},
		"2160P in spaces":                     {Item: open, Folder: main, Resolution: " 2160P "},
		"4K as text":                          {Item: open, Folder: main, Resolution: "4K"},
		"4320p":                               {Item: open, Folder: main, Resolution: "4320p"},
		"missing":                             {Item: open, Folder: main, Missing: true},
		"episode of a mature series":          {Item: show, Episode: show + "-e1", Folder: main},
		"mature episode filed under an open movie": {Item: open, Episode: show + "-e2", Folder: main},
		"open episode filed under a mature movie":  {Item: mature, Episode: kids + "-e1", Folder: main},
		"episode filed under no title":             {Episode: kids + "-e2", Folder: main},
		"episode of a series in the other library": {Item: away, Episode: away + "-e1", Folder: main},
		"deleted episode":                          {Item: kids, Episode: kids + "-e3", Folder: main},
		"deleted episode filed under no title":     {Episode: kids + "-e4", Folder: main},
		"extra":                                    {Extra: open + "-extra", Folder: main},
		"extra of a mature title":                  {Extra: mature + "-extra", Folder: main},
		"extra also linked to its title":           {Item: open, Extra: open + "-extra", Folder: main},
	} {
		f.file(name, seed)
	}
	// Deleting an episode leaves its files, unlinked from it.
	f.exec(`DELETE FROM episodes WHERE content_id = ANY($1)`, []string{kids + "-e3", kids + "-e4"})
	titles = map[string]string{"movie": mature, "series": show, "episode": show + "-e1", "elsewhere": elsewhere}
	return main, other, titles, []string{"missing", "deleted episode filed under no title"}
}

func newParityFixture(t *testing.T) *parityFixture {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	f := &parityFixture{t: t, pool: pool, prefix: fmt.Sprintf("tv-parity-%d-", time.Now().UnixNano()), extras: map[int]bool{}}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_files WHERE starts_with(file_path, $1)`, "/"+f.prefix)
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE starts_with(content_id, $1)`, f.prefix)
	})
	return f
}

// TestTVSlotsAndPlaybackStartAgreeDB pins that a TV slot is shown exactly
// when playback start would authorize its file. The TV projection decides a
// whole guide window in one query of its own (tv.Repository.playableFileIDs)
// and playback start decides one file through PlaybackHandler.loadAuthorizedFile;
// nothing but this test makes the two the same rule. It runs both, as they
// are, over one catalog and every kind of limit a scope carries, and fails
// on any file they disagree on.
//
// An extra's file is the one intended difference: playback authorizes it
// through its parent title, and a TV schedule never plays one.
func TestTVSlotsAndPlaybackStartAgreeDB(t *testing.T) {
	f := newParityFixture(t)
	ctx := context.Background()
	main, other, titles, never := f.seed()

	var userID int
	if err := f.pool.QueryRow(ctx, `INSERT INTO users (username, role, live_access) VALUES ($1, 'user', 'all') RETURNING id`, f.prefix+"user").Scan(&userID); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	f.exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'viewer')`, f.prefix+"profile", userID)

	repo := tv.NewRepository(f.pool)
	channel, err := repo.CreateChannel(ctx, tv.Channel{SourceID: tv.ScheduledSourceID, Name: f.prefix + "channel", Enabled: true, Present: true})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_channels WHERE id = $1`, channel.ID) })
	start := time.Now().UTC().Truncate(time.Hour)
	for i, fileID := range f.files {
		if _, err := repo.CreateProgram(ctx, tv.Program{
			ChannelID: channel.ID, StartAt: start.Add(time.Duration(i) * time.Hour), EndAt: start.Add(time.Duration(i+1) * time.Hour),
			Origin: tv.ProgramOriginScheduled, FileID: &fileID,
		}); err != nil {
			t.Fatalf("create slot: %v", err)
		}
	}
	projector := tv.NewProjector(repo)
	playback := &PlaybackHandler{
		fileResolver: scanner.NewFileRepository(f.pool), ItemAccess: catalog.NewItemRepository(f.pool),
		EpisodeLookup: catalog.NewEpisodeRepository(f.pool), ExtraLookup: catalog.NewExtraRepository(f.pool),
	}

	for name, scope := range parityScopes(access.Scope{UserID: userID, ProfileID: f.prefix + "profile"}, main, other, titles) {
		guide, err := projector.GuideWindow(ctx, scope, []string{channel.ID}, start, start.Add(time.Duration(len(f.files))*time.Hour))
		if err != nil || len(guide.Rows) != 1 {
			t.Fatalf("%s: guide = %d rows, %v; want the channel's", name, len(guide.Rows), err)
		}
		shown := map[int]bool{}
		for _, cell := range guide.Rows[0].Cells {
			if cell.Program != nil {
				shown[*cell.Program.FileID] = true
			}
		}
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		request = request.WithContext(access.SetScope(request.Context(), scope))
		for i, fileID := range f.files {
			_, err := playback.loadAuthorizedFile(request, fileID)
			if err != nil && !errors.Is(err, catalog.ErrItemNotFound) && !errors.Is(err, catalog.ErrEpisodeNotFound) {
				t.Fatalf("%s: playback start of %q: %v", name, f.names[i], err)
			}
			plays := err == nil
			switch {
			case f.extras[fileID]:
				if shown[fileID] {
					t.Errorf("%s: TV shows %q, the file of an extra", name, f.names[i])
				}
			case shown[fileID] != plays:
				t.Errorf("%s: %q: TV shows the slot %v, playback start authorizes the file %v", name, f.names[i], shown[fileID], plays)
			case name == "no limits" && !plays && !slices.Contains(never, f.names[i]):
				t.Errorf("%q plays for nobody; the matrix would compare nothing on it", f.names[i])
			}
		}
	}
}

// parityScopes is base under every kind of limit a scope carries, one or two
// at a time.
func parityScopes(base access.Scope, main, other int, titles map[string]string) map[string]access.Scope {
	ceiling := access.MaturityLimits{MaxContentRating: "PG-13"}
	scoped := func(edit func(*access.Scope)) access.Scope {
		scope := base
		edit(&scope)
		return scope
	}
	libraries := func(allowed, hidden []int) access.Scope {
		return scoped(func(s *access.Scope) { s.AllowedLibraryIDs, s.DisabledLibraryIDs = allowed, hidden })
	}
	limits := func(limits access.MaturityLimits) access.Scope {
		return scoped(func(s *access.Scope) { s.MaturityLimits = limits })
	}
	quality := func(ceiling string) access.Scope {
		return scoped(func(s *access.Scope) { s.MaxPlaybackQuality = ceiling })
	}
	return map[string]access.Scope{
		"no limits":                          base,
		"main allowed":                       libraries([]int{main}, nil),
		"the other library allowed":          libraries([]int{other}, nil),
		"both libraries allowed":             libraries([]int{main, other}, nil),
		"no library allowed":                 libraries([]int{}, nil),
		"the other library hidden":           libraries(nil, []int{other}),
		"main hidden":                        libraries(nil, []int{main}),
		"main allowed and hidden":            libraries([]int{main}, []int{main}),
		"both allowed, the other hidden":     libraries([]int{main, other}, []int{other}),
		"a rating ceiling":                   limits(ceiling),
		"a lower rating ceiling":             limits(access.MaturityLimits{MaxContentRating: "G"}),
		"a blank rating ceiling":             limits(access.MaturityLimits{MaxContentRating: " "}),
		"a not-rated rating ceiling":         limits(access.MaturityLimits{MaxContentRating: "NR"}),
		"a blank ceiling, unrated allowed":   limits(access.MaturityLimits{MaxContentRating: " ", AllowUnratedContent: true}),
		"a ceiling, unrated allowed":         limits(access.MaturityLimits{MaxContentRating: "PG-13", AllowUnratedContent: true}),
		"an advisory age limit":              limits(access.MaturityLimits{MaxAdvisoryAge: 10}),
		"a required advisory age":            limits(access.MaturityLimits{MaxAdvisoryAge: 10, RequireAdvisoryAge: true}),
		"an advisory age required, no limit": limits(access.MaturityLimits{RequireAdvisoryAge: true}),
		"a ceiling and an advisory limit":    limits(access.MaturityLimits{MaxContentRating: "PG-13", MaxAdvisoryAge: 10, RequireAdvisoryAge: true}),
		"a movie allowed above the ceiling":  limits(ceiling.WithAllowedTitles([]string{titles["movie"]})),
		"a series allowed above the ceiling": limits(ceiling.WithAllowedTitles([]string{titles["series"]})),
		"an allowance naming an episode":     limits(ceiling.WithAllowedTitles([]string{titles["episode"]})),
		"an allowance outside the allowed library": scoped(func(s *access.Scope) {
			s.AllowedLibraryIDs = []int{main}
			s.MaturityLimits = ceiling.WithAllowedTitles([]string{titles["elsewhere"]})
		}),
		"an allowance above an advisory limit": limits(access.MaturityLimits{MaxAdvisoryAge: 10, RequireAdvisoryAge: true}.
			WithAllowedTitles([]string{titles["movie"], titles["series"]})),
		"quality up to 1080p":             quality(access.PlaybackQualityStandard),
		"quality up to 2160p":             quality(access.PlaybackQuality4K),
		"quality ceiling 2160P in spaces": quality(" 2160P "),
		"quality ceiling 4K as text":      quality("4K"),
		"quality ceiling 1440p as text":   quality("1440p"),
		"an unreadable quality ceiling":   quality("best"),
		"a library, a ceiling and a quality ceiling": scoped(func(s *access.Scope) {
			s.AllowedLibraryIDs, s.MaturityLimits, s.MaxPlaybackQuality = []int{main}, ceiling, access.PlaybackQualityStandard
		}),
	}
}
