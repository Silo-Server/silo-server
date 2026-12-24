package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A renamed folder keeps its item, and with it the listening progress: a
// provider-matched book whose provider year differs from the tag year, and a
// book whose files predate base_year (migration 078 left them at 0) and whose
// item year still equals the tag year.
func TestAudiobookRenamedFolderFindsMatchedItemDB(t *testing.T) {
	for _, tc := range []struct {
		name     string
		itemYear int
		fileYear int
	}{
		{"provider year differs from the tag", 2008, 2005},
		{"files from before base_year", 2005, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			renamedFolderKeepsItem(t, tc.itemYear, tc.fileYear)
		})
	}
}

func renamedFolderKeepsItem(t *testing.T, itemYear, fileYear int) {
	t.Helper()
	pool := newBookScanTestPool(t)
	folder := newBookScanTestFolder(t, pool, "audiobooks")
	ctx := t.Context()
	id := fmt.Sprintf("renamed-matched-%d", folder.ID)
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id,type,title,status,year,genres)
VALUES ($1,'audiobook','Emma','',$2,'{}'::text[])`, id, itemYear); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE content_id=$1`, id)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id=$1`, id)
	})
	for _, stmt := range []string{
		`INSERT INTO media_item_libraries (content_id,media_folder_id) VALUES ($1,$2)`,
		`INSERT INTO media_item_provider_ids (content_id,provider,provider_id,item_type) VALUES ($1,'audible',$1,'audiobook')`,
	} {
		args := []any{id}
		if strings.Contains(stmt, "media_folder_id") {
			args = append(args, folder.ID)
		}
		if _, err := pool.Exec(ctx, stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	s := NewScanner(NewFileRepository(pool), "ffprobe", nil, 1, false, 0)
	var credits []models.ItemPerson
	for _, c := range []struct {
		name string
		kind models.PersonKind
	}{{"Jane Austen", models.PersonKindAuthor}, {"Juliet Stevenson", models.PersonKindNarrator}} {
		personID, err := s.personRepo.FindOrCreate(ctx, models.Person{Name: c.name})
		if err != nil {
			t.Fatal(err)
		}
		credits = append(credits, models.ItemPerson{Person: models.Person{ID: personID}, Kind: c.kind})
	}
	if err := s.itemRepo.ReplacePeople(ctx, id, credits); err != nil {
		t.Fatal(err)
	}
	// The tag year is 2005; the file stored fileYear when it was scanned.
	oldDir := t.TempDir()
	if _, err := s.fileRepo.Upsert(ctx, models.MediaFile{ContentID: id, MediaFolderID: folder.ID, FilePath: filepath.Join(oldDir, "book.m4b"),
		ObservedRootPath: oldDir, CanonicalRootPath: oldDir, BaseTitle: "Emma", BaseYear: fileYear, BaseType: "audiobook", Duration: 36000}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE media_files SET missing_since = NOW() WHERE content_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(oldDir); err != nil { // an old empty folder would be a mount that dropped
		t.Fatal(err)
	}

	newDir := t.TempDir()
	path := filepath.Join(newDir, "book.m4b")
	if err := os.WriteFile(path, []byte("book"), 0o600); err != nil {
		t.Fatal(err)
	}
	book := &parsedAudiobook{Title: "Emma", Author: "Jane Austen", Narrator: "Juliet Stevenson", Year: 2005,
		Files: []parsedAudiobookFile{{Path: path, Duration: 36000}}}
	home, err := s.settleAudiobook(ctx, pool, folder, new(bookProbes), newDir, canonicalTestPath(t, newDir), []audiobookDiskFile{{Path: path, Size: 4}}, book)
	if err != nil {
		t.Fatal(err)
	}
	if home.contentID != id {
		t.Fatalf("renamed folder got content ID %s, want the matched item %s", home.contentID, id)
	}
}

// A rescan of a retagged book keeps the authors and narrators an admin locked
// with the crew lock, and replaces them when the lock is off.
func TestAudiobookRescanKeepsCrewLockedCreditsDB(t *testing.T) {
	for _, tc := range []struct {
		name   string
		locked string
		want   []string
	}{
		{"crew locked", "{5}", []string{"Stored Author", "Stored Narrator"}},
		{"unlocked", "{}", []string{"Tagged Author", "Tagged Narrator"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := newBookScanTestPool(t)
			folder := newBookScanTestFolder(t, pool, "audiobooks")
			ctx := t.Context()
			id := fmt.Sprintf("credit-lock-%d", folder.ID)
			for _, stmt := range []struct {
				sql  string
				args []any
			}{
				{`INSERT INTO media_items (content_id,type,title,status,genres,locked_fields) VALUES ($1,'audiobook','Book','local','{}'::text[],$2::integer[])`, []any{id, tc.locked}},
				{`INSERT INTO media_item_libraries (content_id,media_folder_id) VALUES ($1,$2)`, []any{id, folder.ID}},
			} {
				if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
					t.Fatal(err)
				}
			}
			s := NewScanner(NewFileRepository(pool), "ffprobe", nil, 1, false, 0)
			var stored []models.ItemPerson
			for i, c := range []struct {
				name string
				kind models.PersonKind
			}{{"Stored Author", models.PersonKindAuthor}, {"Stored Narrator", models.PersonKindNarrator}} {
				personID, err := s.personRepo.FindOrCreate(ctx, models.Person{Name: c.name})
				if err != nil {
					t.Fatal(err)
				}
				stored = append(stored, models.ItemPerson{Person: models.Person{ID: personID}, Kind: c.kind, SortOrder: i})
			}
			if err := s.itemRepo.ReplacePeople(ctx, id, stored); err != nil {
				t.Fatal(err)
			}

			tagged, err := s.resolveBookPeople(ctx, (&parsedAudiobook{Author: "Tagged Author", Narrator: "Tagged Narrator"}).credits())
			if err != nil {
				t.Fatal(err)
			}
			if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				return s.writeBookCreditsTx(ctx, tx, id, tagged, nil, false, lockedFieldCrew)
			}); err != nil {
				t.Fatal(err)
			}
			people, err := s.itemRepo.GetPeople(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, p := range people {
				got = append(got, p.Name)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("credits = %v, want %v", got, tc.want)
			}
		})
	}
}
