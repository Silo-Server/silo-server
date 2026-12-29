package audiobooks

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/downloads"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// absTestViewer is the one account of an Audiobookshelf test: any API key signs
// it in, and it sees what filter allows.
type absTestViewer struct {
	userID string
	filter catalog.AccessFilter
}

func (v *absTestViewer) AuthenticateAPIKey(context.Context, string) (abs.Principal, error) {
	return abs.Principal{UserID: v.userID}, nil
}

func (v *absTestViewer) ResolveABSAccess(context.Context, string, string) (catalog.AccessFilter, error) {
	return v.filter, nil
}

func (v *absTestViewer) ResolveABSOwnerAccess(context.Context, string, string) (catalog.AccessFilter, bool, error) {
	return v.filter, true, nil
}

// TestABSFilesOfHiddenBooksDB asks every Audiobookshelf route that hands out
// a file for a book whose files lie in two libraries. The one that hides
// audiobooks serves none of its files, and an ebook cataloged beside the
// audiobook is served only to a viewer who may see that ebook.
func TestABSFilesOfHiddenBooksDB(t *testing.T) {
	pool, users, user := absTestAccount(t)
	ctx := t.Context()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	id := func(name string) string { return fmt.Sprintf("abs-hidden-%d-%s", user.ID, name) }
	book, ebook := id("book"), id("ebook")
	exec(`INSERT INTO media_items (content_id, type, title, content_rating, content_rating_age) VALUES ($1, 'audiobook', 'Book', 'G', 0), ($2, 'ebook', 'Book', 'R', 17)`, book, ebook)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id IN ($1, $2)`, book, ebook)
	})

	files := map[string]string{} // base name → path
	addLibrary := func(name string) int {
		var library int
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (name, type) VALUES ($1, 'books') RETURNING id`, name).Scan(&library); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, library) })
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, book, library)
		return library
	}
	addFile := func(library int, dir, name, contentID string) {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("bytes of "+name), 0o600); err != nil {
			t.Fatal(err)
		}
		files[name] = path
		if contentID != "" {
			exec(`INSERT INTO media_files (media_folder_id, content_id, file_path, observed_root_path, file_size, duration) VALUES ($1, $2, $3, $4, 1, 60)`,
				library, contentID, path, dir)
		}
	}
	// The hiding library is the older one, whose files come first.
	hiding, showing := addLibrary("Hiding"), addLibrary("Showing")
	dir := t.TempDir()
	addFile(hiding, t.TempDir(), "hidden.m4b", book)
	addFile(showing, dir, "shown.m4b", book)
	addFile(showing, dir, "ebook.epub", ebook)
	addFile(showing, dir, "companion.pdf", "")
	exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, ebook, showing)
	folders := catalog.NewFolderRepository(pool)
	setFormats := func(library int, formats ...string) {
		t.Helper()
		if _, err := folders.Update(ctx, library, catalog.UpdateFolderInput{BookFormats: &formats}); err != nil {
			t.Fatal(err)
		}
	}
	setFormats(hiding, "ebook")

	viewer := &absTestViewer{userID: strconv.Itoa(user.ID)}
	fileRepo, items := scanner.NewFileRepository(pool), catalog.NewItemRepository(pool)
	shares, feeds := &ABSShareStore{Pool: pool}, &ABSRSSFeedStore{Pool: pool}
	h := abs.New(abs.Dependencies{
		MediaStore: &ABSMediaStore{Items: items, Files: fileRepo, Pool: pool}, APIKeys: viewer, AccessResolver: viewer,
		ShareStore: shares, RSSFeedStore: feeds,
	})
	h.SetDownloads(downloads.NewService(nil, nil, nil, fileRepo, items, nil, users, items, nil, &config.DownloadConfig{Enabled: true}))
	router := chi.NewRouter()
	h.Mount(router)

	slug, now := id("slug"), time.Now()
	if err := shares.CreateShare(ctx, abs.MediaItemShare{ID: uuid.NewString(), Slug: slug, MediaItemID: book, MediaItemType: "book",
		UserID: viewer.userID, IsDownloadable: true, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := feeds.CreateFeed(ctx, abs.RSSFeed{ID: uuid.NewString(), UserID: viewer.userID, EntityType: abs.FeedEntityLibraryItem,
		EntityID: book, Slug: slug, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	var cookies []*http.Cookie
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer sa_test")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		cookies = append(cookies, rec.Result().Cookies()...)
		return rec
	}
	type itemDetail struct {
		LibraryFiles []struct {
			Ino      string
			Metadata struct{ Filename string }
		}
	}
	detail := func(t *testing.T) (names []string, inos map[string]string) {
		t.Helper()
		var d itemDetail
		if rec := get("/api/items/" + book + "?expanded=1"); json.Unmarshal(rec.Body.Bytes(), &d) != nil {
			t.Fatalf("item detail = %d %s", rec.Code, rec.Body)
		}
		inos = map[string]string{}
		for _, f := range d.LibraryFiles {
			names, inos[f.Metadata.Filename] = append(names, f.Metadata.Filename), f.Ino
		}
		return names, inos
	}
	archive := func(t *testing.T, path string) (names []string) {
		t.Helper()
		body := get(path).Body.Bytes()
		zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
		if err != nil {
			t.Fatalf("%s: %v: %.200s", path, err, body)
		}
		for _, f := range zr.File {
			if !strings.HasSuffix(f.Name, "/") {
				names = append(names, filepath.Base(f.Name))
			}
		}
		return names
	}
	served := func(path string) []string {
		body := get(path).Body.String()
		for name := range files {
			if body == "bytes of "+name {
				return []string{name}
			}
		}
		return nil
	}

	// The inos of every file, read while all of them are shown.
	setFormats(hiding, "audiobook", "ebook")
	_, inos := detail(t)
	setFormats(hiding, "ebook")

	epubHidden := []string{"companion.pdf", "shown.m4b"}
	for _, tc := range []struct {
		name    string
		formats []string
		filter  catalog.AccessFilter
		want    []string
	}{
		{"ebooks shown", []string{"audiobook", "ebook"}, catalog.AccessFilter{}, []string{"companion.pdf", "ebook.epub", "shown.m4b"}},
		{"ebook above the viewer's rating", []string{"audiobook", "ebook"}, catalog.AccessFilter{MaturityLimits: access.MaturityLimits{MaxContentRating: "PG"}}, epubHidden},
		{"ebooks switched off", []string{"audiobook"}, catalog.AccessFilter{}, epubHidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setFormats(showing, tc.formats...)
			viewer.filter = tc.filter
			check := func(place string, got, want []string) {
				t.Helper()
				slices.Sort(got)
				if !slices.Equal(got, want) {
					t.Errorf("%s = %v, want %v", place, got, want)
				}
			}
			names, _ := detail(t)
			check("item detail", names, tc.want)
			check("item archive", archive(t, "/api/items/"+book+"/download"), tc.want)
			check("library archive", archive(t, fmt.Sprintf("/api/libraries/%d/download?ids=%s", showing, book)), tc.want)
			get("/public/share/" + slug) // starts the listener's session
			check("share archive", archive(t, "/public/share/"+slug+"/download"), tc.want)
			check("share track", served("/public/share/"+slug+"/track/1"), []string{"shown.m4b"})
			check("second share track", served("/public/share/"+slug+"/track/2"), nil)
			for name := range files {
				var want []string
				if slices.Contains(tc.want, name) {
					want = []string{name}
				}
				check("file "+name, served("/api/items/"+book+"/file/"+inos[name]), want)
				check("download "+name, served("/api/items/"+book+"/file/"+inos[name]+"/download"), want)
			}
			if feed := get("/feed/" + slug).Body.String(); strings.Count(feed, "<enclosure") != 1 || strings.Contains(feed, "hidden.m4b") {
				t.Errorf("feed lists more than the shown file: %s", feed)
			}
		})
	}
}
