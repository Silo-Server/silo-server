package catalog

import (
	"fmt"
	"maps"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// localizationTestPool opens one connection, so the temp tables a test creates
// are the ones its repository sees.
func localizationTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// A correction empties provider and AI text in every language of the corrected
// item only. A manual translation and a locked field stay, and a cleared AI
// field goes back to provider provenance, open to the next provider text.
func TestClearMatchTextDB(t *testing.T) {
	pool := localizationTestPool(t)
	if _, err := pool.Exec(t.Context(), `
		CREATE TEMP TABLE media_item_localizations (LIKE public.media_item_localizations INCLUDING DEFAULTS INCLUDING INDEXES);
		CREATE TEMP TABLE media_item_aliases (LIKE public.media_item_aliases INCLUDING ALL);
		INSERT INTO media_item_aliases (content_id, title, language, kind, provider, snapshot_language)
		VALUES ('fixed', 'Mauvais', 'fr', 'localized', 'tmdb', 'en'), ('other', 'Autre', 'fr', 'localized', 'tmdb', 'en');
		INSERT INTO media_item_localizations (content_id, language, title, sort_title, overview, tagline, poster_path, poster_thumbhash,
			backdrop_path, backdrop_thumbhash, logo_path, overview_source, tagline_source)
		VALUES ('fixed', 'fr', 'Mauvais', 'mauvais', 'Résumé', 'Accroche', 'poster.jpg', '', '', '', 'poster.jpg', 'provider', 'ai'),
		       ('fixed', 'de', 'Falsch', 'falsch', 'Manuell', 'Maschine', 'poster.jpg', '', '', '', 'poster.jpg', 'manual', 'ai'),
		       ('textlock', 'fr', 'Mauvais', 'mauvais', 'Résumé', 'Accroche', 'poster.jpg', '', '', '', 'poster.jpg', 'provider', 'ai'),
		       ('other', 'fr', 'Autre', 'autre', 'Résumé', 'Accroche', 'poster.jpg', '', '', '', 'poster.jpg', 'provider', 'provider');
	`); err != nil {
		t.Fatal(err)
	}
	repo := NewMediaItemLocalizationRepository(pool)
	if err := repo.ClearMatchText(t.Context(), "fixed", false); err != nil {
		t.Fatal(err)
	}
	if err := repo.ClearMatchText(t.Context(), "textlock", true); err != nil {
		t.Fatal(err)
	}

	aliases, err := NewItemAliasRepository(pool).ListByContentIDs(t.Context(), []string{"fixed", "other"})
	if err != nil {
		t.Fatal(err)
	}
	if len(aliases["fixed"]) != 0 || len(aliases["other"]) != 1 {
		t.Errorf("search aliases = %+v, want only the other item's", aliases)
	}

	for _, tc := range []struct {
		id, language string
		want         [6]string
	}{
		{"fixed", "fr", [6]string{"", "", "", "provider", "", "provider"}},
		{"fixed", "de", [6]string{"", "", "Manuell", "manual", "", "provider"}},
		{"textlock", "fr", [6]string{"", "", "Résumé", "provider", "Accroche", "ai"}},
		{"other", "fr", [6]string{"Autre", "autre", "Résumé", "provider", "Accroche", "provider"}},
	} {
		got, err := repo.Get(t.Context(), tc.id, tc.language)
		if err != nil {
			t.Fatal(err)
		}
		if g := [6]string{got.Title, got.SortTitle, got.Overview, got.OverviewSource, got.Tagline, got.TaglineSource}; g != tc.want {
			t.Errorf("%s/%s: title/sort/overview/source/tagline/source = %q, want %q", tc.id, tc.language, g, tc.want)
		}
		// The previous title's artwork goes whatever the locks; another item keeps its own.
		wantArt := ""
		if tc.id == "other" {
			wantArt = "poster.jpg"
		}
		if got.PosterPath != wantArt || got.LogoPath != wantArt {
			t.Errorf("%s/%s: poster = %q, logo = %q, want %q", tc.id, tc.language, got.PosterPath, got.LogoPath, wantArt)
		}
	}
}

// An unchanged refresh still matches the provider IDs and can enqueue image
// work. Only a correction between fetch and write should reject the result.
func TestItemLocalizationRefreshIdentityDB(t *testing.T) {
	pool := localizationTestPool(t)
	ctx := t.Context()
	if _, err := pool.Exec(ctx, `
		CREATE TEMP TABLE media_items (LIKE public.media_items INCLUDING DEFAULTS);
		CREATE TEMP TABLE media_item_localizations (LIKE public.media_item_localizations INCLUDING DEFAULTS INCLUDING INDEXES);
		INSERT INTO media_items (content_id, type, title, status, genres, tmdb_id, tvdb_id, imdb_id, overview)
		VALUES ('item', 'movie', 'Film', 'matched', '{}', '42', '', '', 'Source');
	`); err != nil {
		t.Fatal(err)
	}
	repo := NewMediaItemLocalizationRepository(pool)
	loc := &models.MediaItemLocalization{ContentID: "item", Language: "de", Overview: "Source", Tagline: "Manual"}
	if err := repo.Upsert(ctx, loc); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE media_item_localizations
		SET tagline_source = 'manual', overview_source = 'ai'`); err != nil {
		t.Fatal(err)
	}
	refresh := func(id string, want bool) *models.MediaItemLocalization {
		t.Helper()
		matched, err := repo.UpsertForIdentity(ctx, loc, ItemIdentity{Tmdb: id})
		if err != nil || matched != want {
			t.Fatalf("refresh for %q matched %t, want %t, err %v", id, matched, want, err)
		}
		stored, err := repo.Get(ctx, loc.ContentID, loc.Language)
		if err != nil || stored == nil {
			t.Fatalf("reading localization: %v", err)
		}
		return stored
	}
	if got := refresh("42", true); got.OverviewSource != "provider" {
		t.Errorf("same text kept source %q, want provider", got.OverviewSource)
	}
	if _, err := pool.Exec(ctx, `UPDATE media_item_localizations SET updated_at = '2000-06-01'`); err != nil {
		t.Fatal(err)
	}
	loc.Tagline = "Provider"
	if got := refresh("42", true); got.UpdatedAt.Year() != 2000 || got.Tagline != "Manual" {
		t.Errorf("unchanged refresh wrote the manual row: %+v", got)
	}
	loc.Overview = ""
	if got := refresh("99", false); got.Overview != "Source" {
		t.Errorf("stale refresh changed the overview to %q", got.Overview)
	}
	if got := refresh("42", true); got.Overview != "" || got.Tagline != "Manual" {
		t.Errorf("base copy should clear, manual text should stay: %+v", got)
	}
}

// Titles the providers sent in other languages fill the item's rows without
// touching what else a row holds, and never against a locked title or for a
// match the item no longer has. A title locked later shows in every language.
func TestUpsertTitlesForIdentityDB(t *testing.T) {
	pool := localizationTestPool(t)
	ctx := t.Context()
	if _, err := pool.Exec(ctx, `
		CREATE TEMP TABLE media_items (LIKE public.media_items INCLUDING DEFAULTS);
		CREATE TEMP TABLE media_item_aliases (LIKE public.media_item_aliases INCLUDING ALL);
		CREATE TEMP TABLE media_item_localizations (LIKE public.media_item_localizations INCLUDING DEFAULTS INCLUDING INDEXES);
		INSERT INTO media_items (content_id, type, title, status, genres, tmdb_id, locked_fields)
		VALUES ('open', 'movie', 'The Godfather', 'matched', '{}', '238', '{}'),
		       ('locked', 'movie', 'My Title', 'matched', '{}', '238', ARRAY[0]);
		INSERT INTO media_item_localizations (content_id, language, title, sort_title, overview, tagline, overview_source,
			poster_path, poster_thumbhash, backdrop_path, backdrop_thumbhash, logo_path)
		VALUES ('open', 'de', '', '', 'KI-Text.', '', 'ai', '', '', '', '', ''),
		       ('open', 'it', 'Vecchio', 'Vecchio', '', '', 'provider', '', '', '', '', ''),
		       ('open', 'nl', 'Oud', 'Oud', '', '', 'provider', '', '', '', '', '');
	`); err != nil {
		t.Fatal(err)
	}
	repo := NewMediaItemLocalizationRepository(pool)
	titles := []LocalizedTitle{
		{Language: "fr", Title: "Le Parrain", SortTitle: "Parrain"}, {Language: "de", Title: "Der Pate", SortTitle: "Pate"}, {Language: "it", Title: "Il padrino", SortTitle: "padrino"},
		{Language: "nl", Title: "The Godfather", SortTitle: "Godfather"}, {Language: "sv", Title: "The Godfather", SortTitle: "Godfather"},
	}
	held := ItemIdentity{Tmdb: "238"}
	for _, step := range []struct {
		name     string
		id       string
		identity ItemIdentity
		replace  bool
		want     map[string]string
	}{
		{"another identity", "open", ItemIdentity{Tmdb: "1"}, true, map[string]string{"de": "", "it": "Vecchio", "nl": "Oud"}},
		{"locked title", "locked", held, true, map[string]string{}},
		{"fill", "open", held, false, map[string]string{"fr": "Le Parrain", "de": "Der Pate", "it": "Vecchio", "nl": "Oud"}},
		// Dutch and Swedish share the item's title, so neither stores it.
		{"replace", "open", held, true, map[string]string{"fr": "Le Parrain", "de": "Der Pate", "it": "Il padrino", "nl": ""}},
	} {
		for i := range titles {
			titles[i].Replace = step.replace
		}
		if err := repo.UpsertTitlesForIdentity(ctx, step.id, titles, step.identity); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		rows, err := repo.ListByContentID(ctx, step.id)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, row := range rows {
			got[row.Language] = row.Title
		}
		if !maps.Equal(got, step.want) {
			t.Errorf("%s: titles = %v, want %v", step.name, got, step.want)
		}
	}

	// A refresh that no longer sends the titles, as with the setting off, drops
	// the search aliases but not one of a title viewers still see.
	aliases := NewItemAliasRepository(pool)
	for _, sent := range [][]models.MediaItemAlias{
		{{Title: "Le Parrain", Language: "fr", Kind: "localized"}, {Title: "Ristiisä", Language: "fi", Kind: "localized"}}, nil,
	} {
		if err := aliases.RefreshProviderLanguage(ctx, "open", "tmdb", "en", sent, true); err != nil {
			t.Fatal(err)
		}
	}
	left, err := aliases.ListByContentIDs(ctx, []string{"open"})
	if err != nil {
		t.Fatal(err)
	}
	if len(left["open"]) != 1 || left["open"][0].Title != "Le Parrain" {
		t.Errorf("search aliases = %+v, want only the shown French title", left["open"])
	}

	german, err := repo.Get(ctx, "open", "de")
	if err != nil {
		t.Fatal(err)
	}
	if german.Overview != "KI-Text." || german.OverviewSource != "ai" {
		t.Errorf("German overview = %q from %q, want the AI text kept", german.Overview, german.OverviewSource)
	}
	shown := applyItemLocalization(&models.MediaItem{Title: "My Title", LockedFields: []int{fieldNameLocked}}, german)
	if shown.Title != "My Title" || shown.Overview != "KI-Text." {
		t.Errorf("locked item shows title %q, overview %q, want its own title and the German overview", shown.Title, shown.Overview)
	}
}

// Provider descriptions fill empty text and take the place of an AI
// translation, never of a manual one, and only replace provider text when asked
// to. They stay out of a locked description and of a match the item no longer
// has, and a description locked later shows in every language.
func TestUpsertDescriptionsForIdentityDB(t *testing.T) {
	pool := localizationTestPool(t)
	ctx := t.Context()
	if _, err := pool.Exec(ctx, `
		CREATE TEMP TABLE media_items (LIKE public.media_items INCLUDING DEFAULTS);
		CREATE TEMP TABLE media_item_localizations (LIKE public.media_item_localizations INCLUDING DEFAULTS INCLUDING INDEXES);
		INSERT INTO media_items (content_id, type, title, status, genres, tmdb_id, overview, tagline, locked_fields)
		VALUES ('open', 'movie', 'Film', 'matched', '{}', '238', 'Own', 'Own line', '{}'),
		       ('locked', 'movie', 'Film', 'matched', '{}', '238', 'Mine', '', ARRAY[1]);
		INSERT INTO media_item_localizations (content_id, language, title, sort_title, overview, tagline, overview_source, tagline_source,
			poster_path, poster_thumbhash, backdrop_path, backdrop_thumbhash, logo_path)
		VALUES ('open', 'ai', 'Titel', 'Titel', 'machine', 'machine', 'ai', 'ai', '', '', '', '', ''),
		       ('open', 'ai-equal', '', '', 'new', '', 'ai', 'provider', '', '', '', '', ''),
		       ('open', 'cleared', '', '', '', '', 'manual', 'provider', '', '', '', '', ''),
		       ('open', 'manual', '', '', 'admin', '', 'manual', 'provider', '', '', '', '', ''),
		       ('open', 'old', '', '', 'old', 'old', 'provider', 'provider', '', '', '', '', ''),
		       ('open', 'same', '', '', 'old', '', 'provider', 'provider', '', '', '', '', '');
	`); err != nil {
		t.Fatal(err)
	}
	repo := NewMediaItemLocalizationRepository(pool)
	held := ItemIdentity{Tmdb: "238"}
	stored := map[string]string{"ai": "machine ai|machine ai", "ai-equal": "new ai| provider", "cleared": " manual| provider", "manual": "admin manual| provider", "old": "old provider|old provider", "same": "old provider| provider"}
	for _, step := range []struct {
		name     string
		id       string
		identity ItemIdentity
		replace  bool
		want     map[string]string
	}{
		{"another identity", "open", ItemIdentity{Tmdb: "1"}, true, stored},
		{"locked description", "locked", held, true, map[string]string{}},
		{"fill", "open", held, false, map[string]string{
			"ai": "new provider|machine ai", "ai-equal": "new provider| provider", "cleared": " manual| provider", "manual": "admin manual| provider", "old": "old provider|old provider",
			"same": "old provider| provider", "new": "new provider| provider",
		}},
		// No tagline was sent, so the stored ones stay.
		{"replace", "open", held, true, map[string]string{
			"ai": "new provider|machine ai", "ai-equal": "new provider| provider", "cleared": " manual| provider", "manual": "admin manual| provider", "old": "new provider|old provider",
			"same": " provider| provider", "new": "new provider| provider",
		}},
	} {
		var descriptions []LocalizedDescription
		for _, language := range []string{"ai", "ai-equal", "cleared", "manual", "old", "same", "new", "same-new"} {
			text := "new"
			if strings.HasPrefix(language, "same") {
				text = "Own"
			}
			descriptions = append(descriptions, LocalizedDescription{Language: language, Overview: LocalizedField{Text: text, Sent: true, Replace: step.replace}})
		}
		if err := repo.UpsertDescriptionsForIdentity(ctx, step.id, descriptions, step.identity); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		rows, err := repo.ListByContentID(ctx, step.id)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, row := range rows {
			got[row.Language] = fmt.Sprintf("%s %s|%s %s", row.Overview, row.OverviewSource, row.Tagline, row.TaglineSource)
		}
		if !maps.Equal(got, step.want) {
			t.Errorf("%s: descriptions = %v, want %v", step.name, got, step.want)
		}
	}

	mixed, err := repo.Get(ctx, "open", "ai")
	if err != nil {
		t.Fatal(err)
	}
	if mixed.Title != "Titel" {
		t.Errorf("title = %q, want it left alone", mixed.Title)
	}
	shown := applyItemLocalization(&models.MediaItem{Overview: "Mine", Tagline: "Mine", LockedFields: []int{fieldOverviewLocked}}, mixed)
	if shown.Overview != "Mine" || shown.Tagline != "machine" {
		t.Errorf("locked item shows %q/%q, want its own overview and the translation of its tagline", shown.Overview, shown.Tagline)
	}
}
