package tv

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

func TestPersonalCandidatesDB(t *testing.T) {
	ctx := t.Context()
	f := newContentFixture(t)
	profiles := newProjectionFixtureOn(t, f.scheduleFixture)
	owner := profiles.addProfile(t, "owner", false)
	other := profiles.addProfile(t, "other", false)
	owner.AllowedLibraryIDs = []int{f.folderID}
	s := &PersonalService{repo: f.repo, candidates: f.source}
	check := func(t *testing.T, scope access.Scope, content Content, order RuleOrdering, wantErr error, want ...int) []Candidate {
		t.Helper()
		content, err := NormalizeContent(content)
		if err != nil {
			t.Fatal(err)
		}
		files, err := s.personalCandidates(ctx, scope, content, order)
		var ids []int
		for _, file := range files {
			ids = append(ids, file.FileID)
		}
		slices.Sort(ids)
		if !errors.Is(err, wantErr) || !slices.Equal(ids, want) {
			t.Errorf("selected files %v, %v, want %v, %v", ids, err, want, wantErr)
		}
		return files
	}
	drama := fmt.Sprintf(`{"media_scope":"movie","limit":1,"sort":{"field":"year","order":"desc"},"groups":[{"rules":[{"field":"genre","op":"is","value":%q}]}]}`, f.genre("Drama"))
	// The newest drama must not consume the Smart collection's only place
	// for a viewer who cannot play its only file.
	f.exec(t, `UPDATE media_files SET resolution='2160p' WHERE id=$1`, f.movies["drama-99"])
	standard := owner
	standard.MaxPlaybackQuality = "1080p"
	manual := f.collection(t, "manual", "manual", "drama-85", "show-comedy")
	smart := f.collection(t, "smart", "smart")
	f.exec(t, `UPDATE library_collections SET query_definition = $2 WHERE id = $1`, smart, drama)
	synced := f.collection(t, "synced", "mdblist", "comedy-99", "drama-85")
	library := func(id string) Content {
		return Content{Sources: ContentSources{LibraryCollectionIDs: []string{id}}}
	}
	t.Run("library collections", func(t *testing.T) {
		check(t, owner, library(manual), RuleOrderingShuffle, nil, f.want("drama-85", "show-comedy")...)
		files := check(t, owner, library(synced), RuleOrderingCollection, nil, f.want("drama-85", "comedy-99")...)
		if len(files) == 2 && files[0].ListRank <= files[1].ListRank {
			t.Error("lost the list's order")
		}
		check(t, owner, library(smart), RuleOrderingShuffle, nil, f.movies["drama-99"])
		check(t, standard, library(smart), RuleOrderingShuffle, nil, f.movies["drama-85"])
		check(t, owner, library(smart), RuleOrderingCollection, ErrInvalidInput)
		denied := owner
		denied.AllowedLibraryIDs = []int{}
		check(t, denied, library(smart), RuleOrderingShuffle, ErrNotFound)
		restricted := f.collection(t, "restricted", "manual", "horror-05")
		f.exec(t, `UPDATE media_items SET advisory_age = 18 WHERE content_id = $1`, f.prefix+"horror-05")
		limited := owner
		limited.MaxAdvisoryAge = 12
		check(t, limited, Content{Sources: ContentSources{LibraryCollectionIDs: []string{manual, restricted}}}, RuleOrderingShuffle, ErrNotFound)
		f.exec(t, `UPDATE library_collections SET visibility = 'hidden' WHERE id = $1`, synced)
		check(t, owner, library(synced), RuleOrderingShuffle, ErrNotFound)
	})
	for name, provider := range map[string]userstore.UserStoreProvider{
		"postgres": pgstore.NewPostgresProvider(f.pool),
		"sqlite":   userdb.NewSQLiteProvider(userdb.NewUserDBPool(userdb.PoolConfig{DataDir: t.TempDir()})),
	} {
		t.Run(name, func(t *testing.T) {
			s.stores = provider
			t.Cleanup(func() { _ = provider.Close() })
			store, err := provider.ForUser(ctx, owner.UserID)
			if err != nil {
				t.Fatal(err)
			}
			makeCollection := func(kind, query string, members ...string) Content {
				t.Helper()
				c, err := store.CreateCollection(ctx, userstore.CreateCollectionInput{
					CreatorProfileID: owner.ProfileID, Name: kind, IsShared: true, CollectionType: kind, QueryDefinition: query,
				})
				if err != nil {
					t.Fatal(err)
				}
				for i, member := range members {
					if err := store.AddCollectionItem(ctx, c.ID, f.prefix+member, i); err != nil {
						t.Fatal(err)
					}
				}
				return Content{Sources: ContentSources{PersonalCollectionIDs: []string{c.ID}}}
			}
			owned := makeCollection("manual", "", "show-comedy", "drama-99")
			files := check(t, owner, owned, RuleOrderingCollection, nil, f.want("show-comedy", "drama-99")...)
			if len(files) == 3 && (files[0].ListRank != 1 || files[1].ListRank != 0 || files[2].ListRank != 0) {
				t.Error("collection order must rank both episodes by their series")
			}
			owned.Sources.LibraryCollectionIDs = []string{manual}
			check(t, other, owned, RuleOrderingShuffle, ErrNotFound)
			check(t, owner, owned, RuleOrderingCollection, ErrInvalidInput)
			owned.Sources.Match = matchAll
			check(t, owner, owned, RuleOrderingShuffle, nil, f.want("show-comedy")...)
			empty := makeCollection("manual", "")
			empty.Filter = &catalog.QueryDefinition{LibraryIDs: []int{f.folderID}}
			check(t, owner, empty, RuleOrderingShuffle, nil)
			ownedSmart := makeCollection("smart", drama)
			check(t, owner, ownedSmart, RuleOrderingShuffle, nil, f.movies["drama-99"])
			check(t, standard, ownedSmart, RuleOrderingShuffle, nil, f.movies["drama-85"])
			check(t, owner, ownedSmart, RuleOrderingCollection, ErrInvalidInput)
			viewerRule := makeCollection("smart", `{"groups":[{"rules":[{"field":"watched","op":"is","value":true}]}]}`)
			check(t, owner, viewerRule, RuleOrderingShuffle, ErrInvalidInput)
			check(t, owner, makeCollection("tmdb", "", "horror-05"), RuleOrderingCollection, nil, f.movies["horror-05"])
		})
	}
	t.Run("membership edit between pages", func(t *testing.T) {
		store, err := pgstore.NewPostgresProvider(f.pool).ForUser(ctx, owner.UserID)
		if err != nil {
			t.Fatal(err)
		}
		c, err := store.CreateCollection(ctx, userstore.CreateCollectionInput{CreatorProfileID: owner.ProfileID, Name: "Paged"})
		if err != nil {
			t.Fatal(err)
		}
		f.exec(t, `INSERT INTO user_personal_collection_items(user_id, collection_id, media_item_id, position, added_at)
			SELECT $1, $2, $3 || CASE WHEN i=0 THEN 'drama-85' WHEN i=501 THEN 'drama-99' ELSE i::text END, i, now()
			FROM generate_series(0,501) i`, owner.UserID, c.ID, f.prefix)
		cfg := f.pool.Config()
		cfg.MaxConns = 1
		cfg.ConnConfig.Tracer = &afterQuery{match: "FROM user_personal_collection_items", do: func() {
			if err := store.RemoveCollectionItem(ctx, c.ID, f.prefix+"drama-85"); err != nil {
				t.Fatal(err)
			}
		}}
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
		s.stores = pgstore.NewPostgresProvider(pool)
		check(t, owner, Content{Sources: ContentSources{PersonalCollectionIDs: []string{c.ID}}}, RuleOrderingCollection, nil, f.movies["drama-99"])
	})
	t.Run("access before limits and version choice", func(t *testing.T) {
		hidden := f.addLibrary(t, "hidden")
		series := f.prefix + "show-drama"
		choice := Content{Sources: ContentSources{SeriesIDs: []string{series}}, Episodes: &EpisodeChoice{Mentions: []string{"Two"}}}
		f.exec(t, `UPDATE media_files SET media_folder_id = $2 WHERE id = $1`, f.shows["show-drama"][1], hidden)
		allowed := f.addFile(t, fileSeed{Item: series, Episode: series + "-e2", Folder: f.folderID, Minutes: 30})
		check(t, owner, choice, RuleOrderingShuffle, nil, allowed)
		choice.Sources.SeriesIDs = append(choice.Sources.SeriesIDs, f.prefix+"drama-99")
		check(t, owner, choice, RuleOrderingShuffle, ErrNotFound)
		choice.Sources.SeriesIDs = []string{series}
		limited := owner
		limited.MaxContentRating = "PG"
		f.exec(t, `UPDATE media_items SET content_rating_age = 17 WHERE content_id = $1`, series)
		check(t, limited, choice, RuleOrderingShuffle, ErrNotFound)
		limited.AllowedTitleIDs = []string{series}
		check(t, limited, choice, RuleOrderingShuffle, nil, allowed)
		check(t, owner, Content{Filter: &catalog.QueryDefinition{LibraryIDs: []int{f.folderID, hidden}}}, RuleOrderingShuffle, ErrNotFound)
		f.exec(t, `UPDATE media_files SET resolution = '2160p' WHERE id = ANY($1)`, f.want("drama-85", "drama-99"))
		alternate := f.addFile(t, fileSeed{Item: f.prefix + "drama-99", Folder: f.folderID, Minutes: 90})
		quality := owner
		quality.MaxPlaybackQuality = "1080p"
		s.candidates.limit = 1
		filter := filterOf(ScopeMovies, catalog.QueryRule{Field: "genre", Op: "is", Value: f.genre("Drama")})
		check(t, quality, Content{Filter: filter}, RuleOrderingShuffle, nil, alternate)
		filter.Groups[0].Rules = append(filter.Groups[0].Rules, catalog.QueryRule{Field: "resolution", Op: "is", Value: "2160p"})
		check(t, quality, Content{Filter: filter}, RuleOrderingShuffle, nil)
	})
	t.Run("a saved rule goes on without what is gone", func(t *testing.T) {
		s.stores = pgstore.NewPostgresProvider(f.pool)
		stored := func(content Content, wantErr error, want ...int) {
			t.Helper()
			files, err := s.storedCandidates(ctx, owner, content, RuleOrderingShuffle)
			var ids []int
			for _, file := range files {
				ids = append(ids, file.FileID)
			}
			slices.Sort(ids)
			if !errors.Is(err, wantErr) || !slices.Equal(ids, want) {
				t.Errorf("selected files %v, %v, want %v, %v", ids, err, want, wantErr)
			}
		}
		s.candidates.limit = maxCandidates
		kept := library(manual)
		kept.Sources.SeriesIDs = []string{f.prefix + "deleted"}
		kept.Sources.PersonalCollectionIDs = []string{"deleted"}
		stored(kept, nil, f.want("drama-85", "show-comedy")...)
		kept.Sources.Match = matchAll
		stored(kept, ErrNotFound)
		stored(Content{Sources: ContentSources{SeriesIDs: []string{f.prefix + "deleted"}}}, ErrNotFound)
		// The rule's remaining library still bounds it. Without one it must
		// not fall back to every library.
		comedy := filterOf(ScopeMovies, catalog.QueryRule{Field: "genre", Op: "is", Value: f.genre("Comedy")})
		comedy.LibraryIDs = []int{f.folderID, 1 << 30}
		stored(Content{Filter: comedy}, nil, f.movies["comedy-99"])
		comedy.LibraryIDs = []int{1 << 30}
		stored(Content{Filter: comedy}, ErrNotFound)
	})
	t.Run("a title is restricted after selection", func(t *testing.T) {
		cfg := f.pool.Config()
		cfg.ConnConfig.Tracer = &afterQuery{match: "SELECT mi.content_id FROM media_items mi", do: func() {
			f.exec(t, `UPDATE media_items SET advisory_age = 18 WHERE content_id = $1`, f.prefix+"comedy-99")
		}}
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
		s.repo = NewRepository(pool)
		limited := owner
		limited.MaxAdvisoryAge = 12
		filter := filterOf(ScopeMovies, catalog.QueryRule{Field: "genre", Op: "is", Value: f.genre("Comedy")})
		check(t, limited, Content{Filter: filter}, RuleOrderingShuffle, nil)
	})
}
