package intromarkers

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/migrations"
)

// The benchmark library's files look like a typical web release: a dozen
// untitled chapters, three audio tracks, ten embedded subtitle tracks, and
// two sidecars.
const (
	benchVideoTracks = `[{"codec":"hevc","dv_config_present":false,"dv_bl_compat_id_present":false,"hdr10_plus":false,"profile":"Main 10","level":150,
		"width":3840,"height":2160,"aspect_ratio":"16:9","interlaced":false,"frame_rate":"24000/1001","bitrate":15000000,"video_range":"HDR",
		"video_range_type":"HDR10","color_range":"tv","color_primaries":"bt2020","color_space":"bt2020nc","color_transfer":"smpte2084",
		"bit_depth":10,"pixel_format":"yuv420p10le","reference_frames":1}]`
	benchAudioTracks = `[{"title":"Surround","language":"en","codec":"eac3","layout":"5.1(side)","channels":6,"bitrate":768000,"sample_rate":48000,"default":true},
		{"language":"es","codec":"eac3","layout":"5.1(side)","channels":6,"bitrate":768000,"sample_rate":48000},
		{"title":"Commentary","language":"en","codec":"aac","layout":"stereo","channels":2,"bitrate":128000,"sample_rate":48000}]`
	benchSubtitleTracks = `(SELECT jsonb_agg(jsonb_build_object('index', 3 + s, 'language', (ARRAY['en','es','fr','de','it','pt-BR','ja','ko','nl','sv'])[s],
		'codec', 'subrip', 'title', 'Subtitle ' || s, 'forced', s = 2, 'default', s = 1, 'hearing_impaired', s = 3, 'external', false)) FROM generate_series(1, 10) s)`
	benchExternalSubtitles = `(SELECT jsonb_agg(jsonb_build_object('path', '/media/series/' || i || '/episode.' || l || '.srt', 'language', l,
		'format', 'srt', 'forced', false, 'default', false, 'hearing_impaired', false)) FROM unnest(ARRAY['en','es']) l)`
	benchChapters = `(SELECT jsonb_agg(jsonb_build_object('index', c, 'title', 'Chapter ' || c + 1, 'start_seconds', c * 210.5, 'end_seconds', (c + 1) * 210.5))
		FROM generate_series(0, 11) c)`
)

const benchEpisodesPerSeason = 12

// benchLibrary seeds an empty database's library of seasons with one
// analysis settled, and returns an analyzer over it that needs no ffmpeg.
func benchLibrary(b *testing.B, seasons int) (*Analyzer, *pgxpool.Pool) {
	b.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		b.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(pool.Close)
	if err := database.RunMigrations(ctx, pool, migrations.FS, "sql"); err != nil {
		b.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		b.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			b.Fatal(err)
		}
	}
	const prefix = "marker-bench-"
	clean := func() {
		exec(`DELETE FROM media_folders WHERE name = $1`, prefix+"library")
		exec(`DELETE FROM media_items WHERE content_id = $1`, prefix+"series")
	}
	clean()
	b.Cleanup(clean)
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled, intro_detection_enabled) VALUES ('series', $1, true, true) RETURNING id`,
		prefix+"library").Scan(&folderID); err != nil {
		b.Fatal(err)
	}
	exec(`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Marker benchmark')`, prefix+"series")
	exec(`INSERT INTO seasons (content_id, series_id, season_number)
		SELECT $1 || 's' || s, $1 || 'series', s FROM generate_series(1, $2::int) s`, prefix, seasons)
	exec(`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number)
		SELECT $1 || 's' || s || 'e' || e, $1 || 'series', $1 || 's' || s, s, e
		FROM generate_series(1, $2::int) s, generate_series(1, $3::int) e`, prefix, seasons, benchEpisodesPerSeason)
	exec(`INSERT INTO media_files (media_folder_id, file_path, file_hash, episode_id, season_number, episode_number, file_size, duration,
			codec_video, codec_audio, video_tracks, audio_tracks, subtitle_tracks, external_subtitles, chapters)
		SELECT $4, '/media/series/' || i || '/episode.mkv', md5(i::text), $1 || 's' || s || 'e' || e, s, e, 2000000000 + i, 2526,
			'hevc', 'eac3', $5::jsonb, $6::jsonb, `+benchSubtitleTracks+`, `+benchExternalSubtitles+`, `+benchChapters+`
		FROM generate_series(1, $2::int) s, generate_series(1, $3::int) e, LATERAL (SELECT (s - 1) * $3::int + e AS i) n`,
		prefix, seasons, benchEpisodesPerSeason, folderID, benchVideoTracks, benchAudioTracks)
	exec(`ANALYZE media_files`)
	exec(`ANALYZE episodes`)

	analyzer := &Analyzer{repo: NewRepository(pool), extractor: benchExtractor{}, config: DefaultConfig("ffmpeg"), logger: slog.New(slog.DiscardHandler), workers: 1}
	if _, err := analyzer.RunEpisodes(ctx, allMarkerKinds, nil); err != nil {
		b.Fatal(err)
	}
	return analyzer, pool
}

// benchExtractor fingerprints every file with audio no other file shares.
type benchExtractor struct{}

func (benchExtractor) Preflight(context.Context) error { return nil }

func (benchExtractor) Extract(_ context.Context, c Candidate) (Fingerprint, bool, error) {
	cfg := DefaultConfig("ffmpeg")
	return *cachedFingerprint(c, cfg, randomPoints(64, uint64(c.FileID), 0)), true, nil
}

func (benchExtractor) ExtractCredits(context.Context, Candidate) (Fingerprint, bool, error) {
	return Fingerprint{}, false, nil
}

// BenchmarkRunEpisodes measures the scheduled episode pass against
// PostgreSQL: over a library nothing changed in, and over one where every
// file's row was written since the last run without changing what detection
// reads, which is the cost of checking a changed season before any audio.
func BenchmarkRunEpisodes(b *testing.B) {
	const seasons = 1000
	analyzer, pool := benchLibrary(b, seasons)
	run := func(b *testing.B) {
		b.Helper()
		summary, err := analyzer.RunEpisodes(b.Context(), allMarkerKinds, nil)
		if err != nil {
			b.Fatal(err)
		}
		if summary.FilesConsidered != seasons*benchEpisodesPerSeason || summary.GroupsSkipped != seasons || summary.CreditsGroupsSkipped != seasons {
			b.Fatalf("summary %+v, want every group of %d seasons skipped", summary, seasons)
		}
	}
	b.Run("unchanged", func(b *testing.B) {
		run(b)
		b.ReportAllocs()
		for b.Loop() {
			run(b)
		}
	})
	b.Run("rewritten", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			b.StopTimer()
			if _, err := pool.Exec(b.Context(), `UPDATE media_files SET updated_at = now()`); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
			run(b)
		}
	})
}

// BenchmarkSeasonSignatures measures both kinds' signatures of one season.
func BenchmarkSeasonSignatures(b *testing.B) {
	season := make([]Candidate, 0, 24)
	for i := range cap(season) {
		c := Candidate{FileID: 1000 + i, EpisodeID: fmt.Sprintf("0190f3a2-7c1e-7b3a-9d55-%012d", i), SeasonID: "season", MediaFolderID: 1,
			FileHash: fmt.Sprintf("%040d", i), FileSize: 2_000_000_000, DurationSeconds: 2526, CodecVideo: "hevc", CodecAudio: "eac3"}
		for n := range 12 {
			c.Chapters = append(c.Chapters, models.MediaChapter{Title: fmt.Sprintf("Chapter %d", n+1), StartSeconds: float64(n) * 210.5, EndSeconds: float64(n+1) * 210.5})
		}
		var tracks []string
		for n, language := range []string{"en", "es", "fr", "de", "it", "pt-BR", "ja", "ko", "nl", "sv"} {
			tracks = append(tracks, fmt.Sprintf(`{"index":%d,"language":%q,"codec":"subrip"}`, n+3, language))
		}
		setSubtitles(b, &c, "["+strings.Join(tracks, ",")+"]", fmt.Sprintf(`[{"path":"/media/series/%d/episode.en.srt","language":"en","format":"srt"}]`, i))
		season = append(season, c)
	}
	intro, credits := newCandidateGroup(season, kindIntro), newCandidateGroup(season, kindCredits)
	b.ReportAllocs()
	for b.Loop() {
		if groupInputSignature(intro) == creditsInputSignature(credits.Candidates) {
			b.Fatal("intro and credits signatures are equal")
		}
	}
}
