package catalog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/models"
)

// A profile's excluded custom tags hide every movie and series carrying one
// of them, matched without regard to case, and every episode of a hidden
// series. A title allowance lifts the rating limits only, never a tag.
func TestExcludedCustomTagsHideTitlesPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	prefix := fmt.Sprintf("custom-tags-%d", time.Now().UnixNano())
	id := func(name string) string { return prefix + "-" + name }
	var library int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('movies',$1,true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id=$1`, library)
	})
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, item := range []struct {
		name, kind string
		tags       []string
	}{
		{"gory-movie", "movie", []string{"Gore", "Late night"}},
		{"plain-movie", "movie", []string{}},
		{"other-tag-movie", "movie", []string{"Comfort"}},
		{"gory-series", "series", []string{"gore"}},
		{"plain-series", "series", nil},
	} {
		tags := item.tags
		if tags == nil {
			tags = []string{}
		}
		exec(`INSERT INTO media_items(content_id,type,title,content_rating,content_rating_age,custom_tags) VALUES($1,$2,$1,'PG',8,$3)`, id(item.name), item.kind, tags)
		exec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, id(item.name), library)
	}
	for _, series := range []string{"gory-series", "plain-series"} {
		exec(`INSERT INTO episodes(content_id,series_id,season_number,episode_number,title) VALUES($1,$2,1,1,'Pilot')`, id(series+"-e1"), id(series))
	}

	everything := []string{id("gory-movie"), id("plain-movie"), id("other-tag-movie"), id("gory-series"), id("plain-series"), id("gory-series-e1"), id("plain-series-e1")}
	visible := func(limits access.MaturityLimits) []string {
		t.Helper()
		got, err := filterAccessibleContentIDs(ctx, pool, everything, nil, nil, limits)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for contentID := range got {
			out = append(out, strings.TrimPrefix(contentID, prefix+"-"))
		}
		slices.Sort(out)
		return out
	}
	unrestricted := []string{"gory-movie", "gory-series", "gory-series-e1", "other-tag-movie", "plain-movie", "plain-series", "plain-series-e1"}
	withoutGore := []string{"other-tag-movie", "plain-movie", "plain-series", "plain-series-e1"}

	for _, tc := range []struct {
		name   string
		limits access.MaturityLimits
		want   []string
	}{
		{"no tags", access.MaturityLimits{}, unrestricted},
		{"case-insensitive tag", access.MaturityLimits{ExcludedTags: []string{"GORE"}}, withoutGore},
		{"tag no title carries", access.MaturityLimits{ExcludedTags: []string{"Absent"}}, unrestricted},
		{"two tags", access.MaturityLimits{ExcludedTags: []string{"gore", "comfort"}}, []string{"plain-movie", "plain-series", "plain-series-e1"}},
		{"with a rating ceiling", access.MaturityLimits{MaxContentRating: "PG-13", ExcludedTags: []string{"Gore"}}, withoutGore},
		{"allowance does not lift a tag", access.MaturityLimits{MaxContentRating: "G", ExcludedTags: []string{"Gore"}}.WithAllowedTitles([]string{id("gory-movie"), id("plain-movie")}), []string{"plain-movie"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := visible(tc.limits); !slices.Equal(got, tc.want) {
				t.Fatalf("visible = %v, want %v", got, tc.want)
			}
		})
	}

	checkTaggedItemListing(t, pool, prefix)
	checkCustomTagList(t, pool, library)
}

// checkTaggedItemListing: every catalog read applies the limits through
// ApplyMaturityLimits over a media_items alias; an item listing is the
// plainest of them.
func checkTaggedItemListing(t *testing.T, pool *pgxpool.Pool, prefix string) {
	t.Helper()
	ctx := t.Context()
	conditions := []string{"mi.content_id LIKE $1"}
	args := []any{prefix + "%"}
	argIdx := 2
	ApplyMaturityLimits("mi", AccessFilter{MaturityLimits: access.MaturityLimits{ExcludedTags: []string{" gore "}}}, &conditions, &args, &argIdx)
	rows, err := pool.Query(ctx, "SELECT mi.content_id FROM media_items mi WHERE "+strings.Join(conditions, " AND ")+" ORDER BY 1", args...)
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for rows.Next() {
		var contentID string
		if err := rows.Scan(&contentID); err != nil {
			t.Fatal(err)
		}
		listed = append(listed, strings.TrimPrefix(contentID, prefix+"-"))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"other-tag-movie", "plain-movie", "plain-series"}; !slices.Equal(listed, want) {
		t.Fatalf("listed = %v, want %v", listed, want)
	}

}

// checkCustomTagList: the tag list counts the titles the viewer can see under
// each tag, one entry per tag whatever its spelling, most used first.
func checkCustomTagList(t *testing.T, pool *pgxpool.Pool, library int) {
	t.Helper()
	ctx := t.Context()
	repo := NewItemRepository(pool)
	for _, tc := range []struct {
		name   string
		filter AccessFilter
		want   []CustomTagCount
	}{
		{"every title", AccessFilter{AllowedLibraryIDs: []int{library}}, []CustomTagCount{{"Gore", 2}, {"Comfort", 1}, {"Late night", 1}}},
		{"hidden titles do not count", AccessFilter{AllowedLibraryIDs: []int{library}, MaturityLimits: access.MaturityLimits{ExcludedTags: []string{"comfort"}}}, []CustomTagCount{{"Gore", 2}, {"Late night", 1}}},
		{"another library", AccessFilter{AllowedLibraryIDs: []int{library + 1_000_000}}, []CustomTagCount{}},
	} {
		t.Run("list "+tc.name, func(t *testing.T) {
			got, err := repo.ListCustomTags(ctx, tc.filter)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("ListCustomTags = %v, want %v", got, tc.want)
			}
		})
	}
}

// A metadata edit stores a movie's custom tags, and a provider refresh, which
// rewrites the item through Upsert, leaves them alone: no provider owns them.
// Other item types take none.
func TestCustomTagsSurviveMetadataRefreshPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	contentID := fmt.Sprintf("custom-tags-refresh-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, contentID+"%")
	})

	repo := NewItemRepository(pool)
	item := &models.MediaItem{ContentID: contentID, Type: "movie", Title: "Before", Genres: []string{"Drama"}}
	if err := repo.Upsert(ctx, item); err != nil {
		t.Fatal(err)
	}
	details := NewDetailService(repo, NewEpisodeRepository(pool), NewSeasonRepository(pool), NewPersonRepository(pool), noFileVersions{})
	tags := []string{"Gore", "Late night"}
	if err := details.UpdateMediaItemMetadata(ctx, contentID, &MetadataUpdate{CustomTags: &tags}); err != nil {
		t.Fatal(err)
	}
	book := &models.MediaItem{ContentID: contentID + "-book", Type: "audiobook", Title: "Book"}
	if err := repo.Upsert(ctx, book); err != nil {
		t.Fatal(err)
	}
	if err := details.UpdateMediaItemMetadata(ctx, book.ContentID, &MetadataUpdate{CustomTags: &tags}); !errors.Is(err, ErrCustomTagsUnsupported) {
		t.Fatalf("custom tags on an audiobook: err = %v, want ErrCustomTagsUnsupported", err)
	}
	item.Title, item.Genres = "After", []string{"Horror"}
	if err := repo.Upsert(ctx, item); err != nil {
		t.Fatal(err)
	}
	got, err := repo.CustomTags(ctx, contentID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, tags) {
		t.Fatalf("custom tags after a refresh = %v, want %v", got, tags)
	}
	if refreshed, err := repo.GetByID(ctx, contentID); err != nil || refreshed.Title != "After" {
		t.Fatalf("the refresh did not land: %+v, %v", refreshed, err)
	}
}
