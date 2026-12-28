package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/usercollections"
)

// --- stage B admin fakes on fakeLibraryAdmin ---

func (f *fakeLibraryAdmin) knownLibrary(id int) error {
	if f.err != nil {
		return f.err
	}
	for _, v := range f.libraries {
		if v.ID == id {
			return nil
		}
	}
	return notFoundLibrary()
}

func fakeQueueStatus(id int) handlers.MetadataMatchQueueStatusView {
	return handlers.MetadataMatchQueueStatusView{LibraryID: id, MovieCount: 2, SeriesCount: 1, RawFileCount: 1, TotalCount: 4, PendingCount: 3, ParkedCount: 1}
}

func (f *fakeLibraryAdmin) GetMetadataMatchQueue(_ context.Context, id, limit, offset int) (handlers.MetadataMatchQueueDetailView, error) {
	if err := f.knownLibrary(id); err != nil {
		return handlers.MetadataMatchQueueDetailView{}, err
	}
	f.lastLimit, f.lastOffset = limit, offset
	parked := fixedTime()
	view := handlers.MetadataMatchQueueDetailView{
		Limit: limit, Offset: offset,
		Movies: []handlers.MovieMatchQueueEntryView{{MediaFileID: 120, MediaFolderID: id, FilePath: "/media/movies/Heat (1995)/Heat.mkv", FirstQueuedAt: fixedTime(), AvailableAt: fixedTime(),
			AttemptCount: 1, State: "parked", FailureKind: "no_match", FailureDetail: json.RawMessage(`{"candidates":0}`), MatcherRevision: 3, ParkedAt: &parked, UpdatedAt: fixedTime()}},
		Series:     []handlers.SeriesMatchQueueEntryView{{MediaFolderID: id, ObservedRootPath: "/media/tv/Severance", FirstQueuedAt: fixedTime(), AvailableAt: fixedTime(), State: "pending", UpdatedAt: fixedTime()}},
		RawFiles:   []handlers.RawMatchBacklogEntryView{{MediaFileID: 121, MediaFolderID: id, FilePath: "/media/movies/unknown.mkv", BaseTitle: "unknown", CreatedAt: fixedTime(), UpdatedAt: fixedTime()}},
		MovieTotal: 2, SeriesTotal: 1, RawFileTotal: 1,
	}
	view.LibraryID, view.MovieCount, view.SeriesCount, view.RawFileCount, view.TotalCount, view.PendingCount, view.ParkedCount = id, 2, 1, 1, 4, 3, 1
	return view, nil
}

func (f *fakeLibraryAdmin) RetryMetadataMatchQueue(_ context.Context, id int) (handlers.MetadataMatchQueueActionView, error) {
	if err := f.knownLibrary(id); err != nil {
		return handlers.MetadataMatchQueueActionView{}, err
	}
	return handlers.MetadataMatchQueueActionView{Status: "queued", LibraryID: id, RawFileRetried: 1, Queue: fakeQueueStatus(id)}, nil
}

func (f *fakeLibraryAdmin) CancelMetadataMatchQueue(_ context.Context, id int) (handlers.MetadataMatchQueueActionView, error) {
	if err := f.knownLibrary(id); err != nil {
		return handlers.MetadataMatchQueueActionView{}, err
	}
	return handlers.MetadataMatchQueueActionView{Status: "cancelled", LibraryID: id, MovieCancelled: 2, SeriesCancelled: 1, RawFileCancelled: 1, TotalCancelled: 4, Queue: handlers.MetadataMatchQueueStatusView{LibraryID: id}}, nil //nolint:misspell // v1 wire value
}

func (f *fakeLibraryAdmin) RefreshLibraryMetadata(_ context.Context, id, userID int, mode adminjob.LibraryRefreshMode) (*models.AdminJob, error) {
	if err := f.knownLibrary(id); err != nil {
		return nil, err
	}
	f.lastUserID = userID
	f.lastRefreshMode = mode
	return &models.AdminJob{ID: "job-2", JobType: "library_refresh", Status: "queued", CreatedByUserID: userID,
		RequestPayload: json.RawMessage(`{"library_id":1,"mode":"` + string(mode) + `"}`), Message: "Queued " + string(mode) + " library metadata refresh", RequestedAt: fixedTime()}, nil
}

func (f *fakeLibraryAdmin) UploadLibraryPoster(_ context.Context, id int, contentType string, data []byte) (handlers.LibraryView, error) {
	if err := f.knownLibrary(id); err != nil {
		return handlers.LibraryView{}, err
	}
	f.lastPosterType, f.lastPosterSize = contentType, len(data)
	view := libraryFixture(id, "Movies")
	view.PosterURL = "https://s3.example.test/library-posters/1.png"
	return view, nil
}

func (f *fakeLibraryAdmin) DeleteLibraryPoster(_ context.Context, id int) error {
	return f.knownLibrary(id)
}

func (f *fakeLibraryAdmin) LibraryProviders(_ context.Context, id int, bookFormats []string) (map[string][]handlers.ChainLevelEntryView, error) {
	if err := f.knownLibrary(id); err != nil {
		return nil, err
	}
	if len(bookFormats) > 0 {
		levels := map[string][]handlers.ChainLevelEntryView{}
		for _, format := range bookFormats {
			levels[format] = []handlers.ChainLevelEntryView{{PluginInstallationID: 4, CapabilityID: format + "s", ProviderSlug: format + "s", Enabled: true}}
		}
		return levels, nil
	}
	return map[string][]handlers.ChainLevelEntryView{
		"movie": {{PluginInstallationID: 3, CapabilityID: "tmdb", ProviderSlug: "tmdb", Priority: 0, Enabled: true}},
	}, nil
}

func (f *fakeLibraryAdmin) SetLibraryProviders(_ context.Context, id int, levels map[string][]handlers.ProviderChainEntryInput) error {
	panic("unused")
}

// --- viewer fakes ---

type fakeLibraryViews struct {
	err error
	// lastViewer is the viewer LibrarySections last saw.
	lastViewer handlers.SectionViewer
}

func fakeCard() handlers.SectionItemView {
	imdb := 8.3
	stamp := "2026-01-02T03:04:05Z"
	pos, dur := 1200.5, 10200.0
	return handlers.SectionItemView{ContentID: "movie:heat-1995", Type: "movie", Title: "Heat", Year: 1995, Runtime: 170, Genres: []string{"Crime"},
		ContentRating: "R", Status: "matched", RatingIMDB: &imdb, PosterURL: "https://s3.example.test/poster.jpg", PositionSeconds: &pos, DurationSeconds: &dur, ProgressUpdatedAt: &stamp,
		OverlaySummary: &models.OverlaySummary{Resolution: "4K", HDR: "Dolby Vision"}, UserState: &handlers.ItemUserStateView{InWatchlist: true}, ItemSource: "in_progress"}
}

func (f *fakeLibraryViews) LibraryLayout(_ context.Context, libraryID int, viewer handlers.SectionViewer) (handlers.SectionLayoutView, error) {
	if f.err != nil {
		return handlers.SectionLayoutView{}, f.err
	}
	f.lastViewer = viewer
	return handlers.SectionLayoutView{Sections: []handlers.SectionLayoutEntryView{{ID: "continue_watching", SectionType: "continue_watching", Title: "Continue Watching", ItemLimit: 20}, {ID: "recently_added", SectionType: "recently_added", Title: "Recently Added", ItemLimit: 20, Customized: true}}}, nil
}

func (f *fakeLibraryViews) LibrarySections(_ context.Context, libraryID int, viewer handlers.SectionViewer) (handlers.SectionsView, error) {
	if f.err != nil {
		return handlers.SectionsView{}, f.err
	}
	f.lastViewer = viewer
	return handlers.SectionsView{Sections: []handlers.SectionView{{ID: "continue_watching", SectionType: "continue_watching", Title: "Continue Watching", ItemLimit: 20, TotalCount: 1, Items: []handlers.SectionItemView{fakeCard()}}}}, nil
}

func (f *fakeLibraryViews) LibrarySectionItems(_ context.Context, libraryID int, sectionID string, viewer handlers.SectionViewer) (handlers.SectionView, error) {
	if f.err != nil {
		return handlers.SectionView{}, f.err
	}
	f.lastViewer = viewer
	if sectionID != "continue_watching" {
		return handlers.SectionView{}, &handlers.APIError{Status: http.StatusNotFound, Code: "not_found", Message: "Section not found"}
	}
	return handlers.SectionView{ID: sectionID, SectionType: "continue_watching", Title: "Continue Watching", ItemLimit: 20, TotalCount: 1, Items: []handlers.SectionItemView{fakeCard()}}, nil
}

func (f *fakeLibraryViews) LibraryBooksHome(_ context.Context, _ int, viewer handlers.SectionViewer, now time.Time) (handlers.BooksHomeView, error) {
	if f.err != nil {
		return handlers.BooksHomeView{}, f.err
	}
	f.lastViewer = viewer
	card := func(id, title string) handlers.SectionItemView {
		return handlers.SectionItemView{ContentID: id, PlayContentID: id + "-audio", Type: "book", Title: title, Genres: []string{}, Status: "matched", Authors: []string{"Arthur Conan Doyle"},
			Book: &handlers.BookCardView{PlayContentID: id + "-audio", Formats: []string{"audiobook", "ebook"}, Format: "audiobook", DurationSeconds: 37440}}
	}
	listening := card("book-ol-1W-audio", "The Sign of the Four")
	listening.PlayContentID, listening.Type, listening.Book, listening.WorkID, listening.PositionSeconds, listening.DurationSeconds = "", "audiobook", nil, "book-ol-1W", new(1200.0), new(16200.0)
	series := func(name string, next int, books ...catalogpkg.SeriesPlaceBook) handlers.BooksHomeSeriesView {
		view := handlers.BooksHomeSeriesView{Authors: []string{"Arthur Conan Doyle"}, BooksHomeSeries: sections.BooksHomeSeries{Name: name, NextID: books[next].ContentID, Books: books, FinishedCount: next, BookCount: len(books), MissingPositions: catalogpkg.SeriesPlace{Books: books}.MissingPositions()}}
		for _, book := range books {
			view.Cards = append(view.Cards, card(book.ContentID, map[string]string{
				"book-ol-1W": "The Sign of the Four", "book-ol-2W": "A Study in Scarlet", "book-ol-3W": "The Hound of the Baskervilles",
				"book-ol-4W": "The Lost World", "book-ol-5W": "The Poison Belt",
			}[book.ContentID]))
		}
		return view
	}
	current := series("Sherlock Holmes", 1, catalogpkg.SeriesPlaceBook{ContentID: "book-ol-2W", Position: 1, Started: true, Finished: true}, catalogpkg.SeriesPlaceBook{ContentID: "book-ol-1W", Position: 2, Started: true}, catalogpkg.SeriesPlaceBook{ContentID: "book-ol-3W", Position: 5})
	next := series("Professor Challenger", 1, catalogpkg.SeriesPlaceBook{ContentID: "book-ol-4W", Position: 1, Started: true, Finished: true}, catalogpkg.SeriesPlaceBook{ContentID: "book-ol-5W", Position: 2})
	return handlers.BooksHomeView{
		InProgress: []handlers.SectionItemView{listening}, Current: &current, Next: []handlers.BooksHomeSeriesView{next},
		Watchlist: []handlers.SectionItemView{card("book-ol-6W", "The White Company")}, Finished: []handlers.SectionItemView{card("book-ol-4W", "The Lost World")}, FinishedYear: 2026, FinishedCount: 1,
	}, nil
}

func (f *fakeLibraryViews) LibraryCollectionsTab(_ context.Context, libraryID, userID int, profileID string) (handlers.LibraryCollectionTabView, error) {
	if f.err != nil {
		return handlers.LibraryCollectionTabView{}, f.err
	}
	creator := profileID
	return handlers.LibraryCollectionTabView{
		LibraryID: libraryID,
		Collections: []handlers.LibraryCollectionView{{ID: "c1", LibraryID: libraryID, LibraryIDs: []int{libraryID}, Slug: "oscar-winners", Title: "Oscar Winners", CollectionType: "manual", Visibility: "visible",
			QueryDefinition: json.RawMessage(`{"filters":[]}`), ManagementMode: "manual", ItemCount: 12, CreatedAt: "2026-01-02T03:04:05Z", UpdatedAt: "2026-01-02T03:04:05Z"}},
		Groups:    []handlers.LibraryCollectionTabGroupView{{ID: "g1", Name: "Mine", Kind: models.GroupKindUserCollections, SortMode: models.GroupSortNameAsc, Collections: []handlers.LibraryCollectionTabEntryView{{ID: "u1", Title: "Rainy days", ItemCount: 4, CreatorProfileID: &creator}}}},
		Ungrouped: &handlers.LibraryCollectionTabUngroupedView{SortOrder: 9999, Collections: []handlers.LibraryCollectionTabEntryView{{ID: "c1", Title: "Oscar Winners", ItemCount: 12, Featured: true}}},
	}, nil
}

func (f *fakeLibraryViews) LibraryUserCollections(_ context.Context, libraryID, userID int, profileID string) ([]usercollections.ServerVisibleCollection, error) {
	if f.err != nil {
		return nil, f.err
	}
	return []usercollections.ServerVisibleCollection{{ID: "u1", CreatorProfileID: profileID, Name: "Rainy days", CollectionType: "manual", ItemCount: 4, CreatedAt: "2026-01-02T03:04:05Z", UpdatedAt: "2026-01-02T03:04:05Z"}}, nil
}

func libraryViewDeps(t *testing.T) Dependencies {
	t.Helper()
	deps, _ := libraryDeps(t)
	deps.LibrarySections = &fakeLibraryViews{}
	deps.LibraryCollections = &fakeLibraryViews{}
	return deps
}

func viewerHeaders() map[string]string { return with(bearer(memberToken), "X-Profile-Id", "p-owner") }

// --- stage B admin tests ---

// --- viewer tests ---
