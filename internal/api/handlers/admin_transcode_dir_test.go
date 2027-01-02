package handlers

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// The transcode directory is written to and swept, so a save must not aim it
// at folders that hold something else, by either settings write.
func TestTranscodeDirSaveRefusesFoldersThatHoldOtherData(t *testing.T) {
	root := t.TempDir()
	artwork := filepath.Join(root, "silo", "artwork")
	shared := filepath.Join(root, "scratch")
	for _, dir := range []string{artwork, filepath.Join(shared, "other-app")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "silo"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		dir     string
		refused bool
	}{
		"filesystem root":      {"/", true},
		"relative path":        {"transcode", true},
		"holds artwork":        {filepath.Join(root, "silo"), true},
		"new, inside artwork":  {filepath.Join(root, "link", "artwork", "transcode"), true},
		"holds a database":     {"/config", true},
		"beside artwork":       {filepath.Join(root, "silo", "transcode"), false},
		"shared, with content": {shared, false},
		"unchanged":            {filepath.Join(artwork, "old"), false},
	} {
		t.Run(name, func(t *testing.T) {
			handler := func() *AdminHandler {
				return &AdminHandler{SettingsRepo: &fakeServerSettingsStore{values: map[string]string{
					artworkLocalPathKey: artwork,
					transcodeDirKey:     filepath.Join(artwork, "old"),
				}}}
			}
			_, batchErr := handler().UpdateAdminSettings(t.Context(), map[string]string{transcodeDirKey: tc.dir}, nil)
			_, singleErr := handler().UpdateAdminSetting(t.Context(), transcodeDirKey, tc.dir, nil)
			if (batchErr != nil) != tc.refused || (singleErr != nil) != tc.refused {
				t.Fatalf("batch = %v, single = %v, want refused = %t", batchErr, singleErr, tc.refused)
			}
		})
	}
}

// The clean-up deletes only folder names it knows, so a plan's folder that
// stopped matching would stay on disk after a crash, with nothing to show it.
func TestOrphanCleanupKnowsPlanTranscodeFolders(t *testing.T) {
	root := t.TempDir()
	planID := playback.DeterministicPlanIDV3("attempt", 1, 1, playback.PlanV3{})
	dir := filepath.Join(root, transportGenerationV3(uuid.NewString(), planID))
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if removed, err := playback.CleanupOrphanedTranscodeDirs(root, nil, 0); err != nil || removed != 1 {
		t.Fatalf("removed = %d, %v; want the folder %s gone", removed, err, filepath.Base(dir))
	}
}

func TestTranscodeDirSaveRefusesLibraryFoldersDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	root := t.TempDir()
	library := filepath.Join(root, "media", "movies")
	var id int
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name) VALUES ('movies', 'Movies') RETURNING id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// t.Context is already canceled here.
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, id)
	})
	// A library path can be relative to the server's working directory.
	t.Chdir(root)
	if _, err := pool.Exec(t.Context(), `INSERT INTO media_folder_paths (media_folder_id, path) VALUES ($1, $2), ($1, 'shows')`, id, library); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		dir     string
		refused bool
	}{
		"equal":           {library, true},
		"containing":      {filepath.Join(root, "media"), true},
		"inside":          {filepath.Join(library, "transcode"), true},
		"inside relative": {filepath.Join(root, "shows", "transcode"), true},
		"sibling":         {library + "-transcode", false},
	} {
		t.Run(name, func(t *testing.T) {
			h := &AdminHandler{pool: pool, SettingsRepo: &fakeServerSettingsStore{}}
			if _, err := h.UpdateAdminSettings(t.Context(), map[string]string{transcodeDirKey: tc.dir}, nil); (err != nil) != tc.refused {
				t.Fatalf("err = %v, want refused = %t", err, tc.refused)
			}
		})
	}
}
