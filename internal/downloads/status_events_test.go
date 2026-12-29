package downloads

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

func statusEventTestRepo(t *testing.T) *Repository {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	admin, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("download_events_%d", time.Now().UnixNano())
	if _, err := admin.Exec(t.Context(), "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	_, err = pool.Exec(t.Context(), `CREATE TABLE downloads(
 id text PRIMARY KEY,user_id integer NOT NULL,profile_id text,device_id text,media_file_id integer NOT NULL,content_id text NOT NULL,episode_id text,batch_id text,
 kind text NOT NULL,status text NOT NULL,format text NOT NULL,quality text NOT NULL,effective_quality text NOT NULL,target_bitrate_kbps integer NOT NULL,revision integer NOT NULL,
 artifact_id text,file_size bigint NOT NULL,bytes_sent bigint NOT NULL,error_message text NOT NULL,created_at timestamptz NOT NULL,updated_at timestamptz NOT NULL,completed_at timestamptz,
 revoked_at timestamptz,revoked_by integer,revoked_reason text NOT NULL DEFAULT '')`)
	if err != nil {
		t.Fatal(err)
	}
	// Registration checks direct links and the range of a combined file.
	_, err = pool.Exec(t.Context(), `
		CREATE TABLE media_files (
			id integer PRIMARY KEY, content_id text, episode_id text, missing_since timestamptz,
			multi_episode_start integer, multi_episode_end integer
		);
		CREATE TABLE episodes (
			content_id text PRIMARY KEY, series_id text, season_number integer, episode_number integer,
			file_season_number integer, file_episode_number integer, unlisted boolean, metadata_source text
		)`)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"20260906025444_download_status_events.sql", "20261119021212_download_client_ip.sql"} {
		migration, err := os.ReadFile("../../migrations/sql/" + name)
		if err != nil {
			t.Fatal(err)
		}
		up, _, _ := strings.Cut(string(migration), "-- +goose Down")
		if _, err := pool.Exec(t.Context(), strings.ReplaceAll(up, "public.", "")); err != nil {
			t.Fatal(err)
		}
	}
	return NewRepository(pool)
}

// seedSchemaFiles stores files in statusEventTestRepo's schema as present
// files linked to their ContentID and EpisodeID.
func seedSchemaFiles(t *testing.T, repo *Repository, files ...*models.MediaFile) {
	t.Helper()
	for _, f := range files {
		var episodeID *string
		if f.EpisodeID != "" {
			episodeID = &f.EpisodeID
		}
		if _, err := repo.pool.Exec(t.Context(), `INSERT INTO media_files (id, content_id, episode_id) VALUES ($1, $2, $3)`, f.ID, f.ContentID, episodeID); err != nil {
			t.Fatal(err)
		}
	}
}
