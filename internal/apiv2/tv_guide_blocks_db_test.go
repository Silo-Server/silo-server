package apiv2

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// seedTVClipsChannel stores a profile and a channel of one-minute clips,
// forty of their own in rotation, from two hours before the returned start
// to twenty-five hours after it. The channel's guide minimum is off.
func seedTVClipsChannel(t *testing.T, pool *pgxpool.Pool) (access.Scope, tv.Channel, time.Time) {
	t.Helper()
	ctx := context.Background()
	prefix := fmt.Sprintf("tv-clips-%d-", time.Now().UnixNano())
	library := seedLibrary(t, pool, prefix+"library")
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role, live_access) VALUES ($1, 'user', 'all') RETURNING id`, prefix+"user").Scan(&userID); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	profile := access.Scope{UserID: userID, ProfileID: prefix + "profile"}
	mustExec(t, pool, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'viewer')`, profile.ProfileID, userID)
	repo := tv.NewRepository(pool)
	channel, err := repo.CreateChannel(ctx, tv.Channel{SourceID: tv.ScheduledSourceID, Name: prefix + "clips", Enabled: true, Present: true})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	t.Cleanup(func() {
		mustExec(t, pool, `DELETE FROM tv_channels WHERE id = $1`, channel.ID)
		mustExec(t, pool, `DELETE FROM media_files WHERE starts_with(file_path, $1)`, "/"+prefix)
		mustExec(t, pool, `DELETE FROM media_items WHERE starts_with(content_id, $1)`, prefix)
		mustExec(t, pool, `DELETE FROM users WHERE id = $1`, userID)
	})
	start := time.Now().UTC().Truncate(time.Hour)
	mustExec(t, pool, `INSERT INTO media_items (content_id, type, title, content_rating, overview, genres)
		SELECT $1 || 'clip-' || n, 'movie', 'Clip ' || n, '', repeat('A clip. ', 30), ARRAY['Short'] FROM generate_series(0, 39) AS n`, prefix)
	mustExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT content_id, $2 FROM media_items WHERE starts_with(content_id, $1)`, prefix, library)
	mustExec(t, pool, `INSERT INTO media_files (content_id, media_folder_id, file_path, duration, file_size)
		SELECT content_id, $2, '/' || content_id, 60, 1 FROM media_items WHERE starts_with(content_id, $1)`, prefix, library)
	mustExec(t, pool, `
		INSERT INTO tv_epg_programs (id, channel_id, start_at, end_at, title, origin, file_id)
		SELECT gen_random_uuid()::text, $1, $3::timestamptz + n * interval '1 minute', $3::timestamptz + (n + 1) * interval '1 minute', 'Clip ' || (n + 120) % 40,
			'scheduled', (SELECT id FROM media_files WHERE file_path = '/' || $2 || 'clip-' || (n + 120) % 40)
		FROM generate_series(-120, 25 * 60 - 1) AS n`, channel.ID, prefix, start)

	return profile, channel, start
}

// TestTVGuideOfAClipsChannelDB reads a day of a seeded channel of one-minute
// clips through the real route, handler and store, with summaries, once with
// the channel's guide minimum off and once at the default five minutes. With
// it off the day is a cell for every clip; at the default it is a block for
// every half-hour, a fraction of the bytes. Blocks need no program details
// or summaries.
func TestTVGuideOfAClipsChannelDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse test database url: %v", err)
	}
	counted := &countedStatements{}
	config.ConnConfig.Tracer = counted
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	profile, channel, start := seedTVClipsChannel(t, pool)
	repo := tv.NewRepository(pool)
	items, episodes := catalogpkg.NewItemRepository(pool), catalogpkg.NewEpisodeRepository(pool)
	manifest, err := settingscontract.Load()
	if err != nil {
		t.Fatal(err)
	}
	viewer := handlers.NewTVViewerHandler(tv.NewProjector(repo), handlers.NewSettingValuesHandler(pgstore.NewPostgresProvider(pool), manifest))
	viewer.SetCatalog(catalogpkg.NewDetailService(items, episodes, catalogpkg.NewSeasonRepository(pool), catalogpkg.NewPersonRepository(pool), scanner.NewFileRepository(pool)), episodes)
	deps := fixtureDeps()
	settings := tv.DefaultSettings()
	settings.Enabled = true
	deps.TV, deps.TVViewer = fakeTV{settings: settings}, tvViewerAs{TVViewerHandler: viewer, scope: profile}
	h := newTestHandler(t, deps)

	day := func() (cells, blocks, programs, bytes int, statements int64) {
		t.Helper()
		for hour := 0; hour < 24; hour += 6 {
			from := start.Add(time.Duration(hour) * time.Hour)
			path := fmt.Sprintf("%s/tv/guide?include=summary&channel_id=%s&start=%s&end=%s", Prefix, channel.ID, from.Format(time.RFC3339), from.Add(6*time.Hour).Format(time.RFC3339))
			before := counted.n.Load()
			rec := do(t, h, http.MethodGet, path, "", tvTestViewer)
			statements = max(statements, counted.n.Load()-before)
			if rec.Code != http.StatusOK {
				t.Fatalf("guide from +%dh: status %d: %s", hour, rec.Code, rec.Body.String())
			}
			bytes += rec.Body.Len()
			var page TVGuide
			decodeBody(t, rec.Body, &page)
			if !page.End.Equal(from.Add(6 * time.Hour)) {
				t.Fatalf("the page from +%dh ends at %s: the row was cut", hour, page.End.Time)
			}
			for _, cell := range page.Items[0].Cells {
				cells++
				if cell.Block != nil {
					blocks++
					programs += cell.Block.ProgramCount
				}
			}
		}
		return cells, blocks, programs, bytes, statements
	}
	setMinimum := func(seconds int) {
		t.Helper()
		current, err := repo.GetChannel(ctx, channel.ID)
		if err != nil {
			t.Fatal(err)
		}
		current.GuideMinSeconds = seconds
		if _, err := repo.UpdateChannel(ctx, current); err != nil {
			t.Fatal(err)
		}
	}
	plainCells, plainBlocks, _, plainBytes, plainStatements := day()
	setMinimum(tv.DefaultGuideMinSeconds)
	cells, blocks, programs, bytes, statements := day()
	t.Logf("a day of one-minute clips, four 6 h reads with summaries: minimum off %d cells, %d bytes, %d statements a page; minimum 300 s %d cells, %d bytes, %d statements a page",
		plainCells, plainBytes, plainStatements, cells, bytes, statements)
	if plainCells != 1440 || plainBlocks != 0 {
		t.Errorf("with the minimum off the day is %d cells and %d blocks; want a cell for each of the 1,440 clips", plainCells, plainBlocks)
	}
	if cells != 48 || blocks != 48 || programs != 1440 {
		t.Errorf("at the default the day is %d cells, %d of them blocks, holding %d programs; want 48 blocks of the 1,440 clips", cells, blocks, programs)
	}
	if bytes*10 > plainBytes {
		t.Errorf("the day is %d bytes merged and %d unmerged; want under a tenth", bytes, plainBytes)
	}
	// The program details query and the two film summary queries go away.
	if statements != 8 || plainStatements != 11 {
		t.Errorf("a page ran %d statements merged and %d unmerged; want 8 and 11", statements, plainStatements)
	}
}
