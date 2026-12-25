package recommendations

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

const signalPageSize = 1000

type signalRepo interface {
	GetWatchedItemIDSet(ctx context.Context, userID int, profileID string) (map[string]struct{}, error)
	GetFavoriteItemIDs(ctx context.Context, userID int, profileID string) ([]string, error)
	GetNotInterestedMarks(ctx context.Context, userID int, profileID string) ([]NotInterestedMark, error)
	EachWatchProgressPage(ctx context.Context, userID int, profileID string, page func([]WatchProgressRow) error) error
	GetEbookReaderProgressForUser(ctx context.Context, userID int, profileID string) ([]WatchProgressRow, error)
	GetRecentCompletedItemIDs(ctx context.Context, userID int, profileID string, limit int) ([]string, error)
	GetRewatchCounts(ctx context.Context, userID int, profileID string) ([]RewatchCount, error)
	ResolveCanonicalItemIDSet(ctx context.Context, contentIDs []string) (map[string]struct{}, error)
	HasSignalRows(ctx context.Context, userID int, profileID string) (bool, error)
}

// SignalReader centralizes profile-scoped recommendation signals. The lists a
// user store pages through (favorites, watchlist, Not interested) come from it
// when one is configured; repo SQL answers without a store provider, and every
// read one query over the store's tables can answer.
type SignalReader struct {
	repo          signalRepo
	storeProvider userstore.UserStoreProvider
}

func NewSignalReader(repo signalRepo, storeProvider userstore.UserStoreProvider) *SignalReader {
	return &SignalReader{
		repo:          repo,
		storeProvider: storeProvider,
	}
}

func (s *SignalReader) storeForUser(ctx context.Context, userID int) (userstore.UserStore, bool, error) {
	if s == nil || s.storeProvider == nil {
		return nil, false, nil
	}

	store, err := s.storeProvider.ForUser(ctx, userID)
	if err != nil {
		return nil, false, fmt.Errorf("open user store for user %d: %w", userID, err)
	}
	if store == nil {
		return nil, false, nil
	}
	return store, true, nil
}

// HasSignals reports whether the profile has anything a taste profile is
// built from: a rating, favorite, watchlist entry, or watch or reading
// progress. It checks existence only, so it stays cheap on every read.
func (s *SignalReader) HasSignals(ctx context.Context, userID int, profileID string) (bool, error) {
	return s.repo.HasSignalRows(ctx, userID, profileID)
}

// signalMemoContextKey keys the context value WithSignalMemo installs.
type signalMemoContextKey struct{}

// signalMemo holds the signals read under one context, by account and profile.
type signalMemo struct {
	mu       sync.Mutex
	profiles map[signalMemoProfile]*profileSignals
}

type signalMemoProfile struct {
	userID    int
	profileID string
}

// profileSignals are the signals one profile's rows are filtered by.
type profileSignals struct {
	watched       signalRead[map[string]struct{}]
	notInterested signalRead[[]NotInterestedMark]
	excluded      signalRead[map[string]struct{}]
	rated         signalRead[map[string]struct{}]
}

// signalRead is one signal's value once done. Its lock is held while the
// signal is read, so callers that want it meanwhile wait for that read.
type signalRead[T any] struct {
	mu    sync.Mutex
	done  bool
	value T
}

// WithSignalMemo returns ctx carrying a memo for the signals recommendation
// rows are filtered by: under it, a profile's watched set, Not interested
// marks, exclusion set and rated titles are each read once however many
// SignalReaders ask, so one request that filters rows and then blends airings
// reads them once. A ctx that already carries a memo is returned as it is, so
// the rows of one Home render share the memo it installed. A value read
// through the memo is shared and must not be modified.
func WithSignalMemo(ctx context.Context) context.Context {
	if _, ok := ctx.Value(signalMemoContextKey{}).(*signalMemo); ok {
		return ctx
	}
	return context.WithValue(ctx, signalMemoContextKey{}, &signalMemo{profiles: map[signalMemoProfile]*profileSignals{}})
}

// memoizedSignal returns the profile's signal from the memo ctx carries,
// reading it on first use, or reads it when ctx carries none. A failed read is
// not kept.
func memoizedSignal[T any](ctx context.Context, userID int, profileID string, signal func(*profileSignals) *signalRead[T], read func() (T, error)) (T, error) {
	memo, _ := ctx.Value(signalMemoContextKey{}).(*signalMemo)
	if memo == nil {
		return read()
	}
	key := signalMemoProfile{userID, profileID}
	memo.mu.Lock()
	signals := memo.profiles[key]
	if signals == nil {
		signals = &profileSignals{}
		memo.profiles[key] = signals
	}
	memo.mu.Unlock()

	kept := signal(signals)
	kept.mu.Lock()
	defer kept.mu.Unlock()
	if !kept.done {
		value, err := read()
		if err != nil {
			return value, err
		}
		kept.value, kept.done = value, true
	}
	return kept.value, nil
}

// WatchedItemIDSet returns the canonical IDs of the titles the profile has
// watched: progress completed or at least half way, episodes counting for
// their series, plus finished ebooks. Under WithSignalMemo it reuses the set
// read earlier for the profile.
func (s *SignalReader) WatchedItemIDSet(ctx context.Context, userID int, profileID string) (map[string]struct{}, error) {
	return memoizedSignal(ctx, userID, profileID, func(p *profileSignals) *signalRead[map[string]struct{}] { return &p.watched }, func() (map[string]struct{}, error) {
		return s.repo.GetWatchedItemIDSet(ctx, userID, profileID)
	})
}

// RecommendationExclusionSet returns the canonical IDs the profile's
// recommendations leave out: the watched set, the profile's favorites, which
// include its taste-seed picks, and the titles it marked Not interested. A
// favorited episode excludes its series, as a watched one does. Watchlist
// titles stay recommendable.
func (s *SignalReader) RecommendationExclusionSet(ctx context.Context, userID int, profileID string) (map[string]struct{}, error) {
	excluded, err := s.WatchedItemIDSet(ctx, userID, profileID)
	if err != nil {
		return nil, err
	}
	favoriteIDs, err := s.favoriteItemIDs(ctx, userID, profileID)
	if err != nil {
		return nil, err
	}
	favorites, err := s.repo.ResolveCanonicalItemIDSet(ctx, favoriteIDs)
	if err != nil {
		return nil, fmt.Errorf("resolve favorite item IDs: %w", err)
	}
	marks, err := s.NotInterestedMarks(ctx, userID, profileID)
	if err != nil {
		return nil, err
	}
	merged := make(map[string]struct{}, len(excluded)+len(favorites)+len(marks))
	for id := range excluded {
		merged[id] = struct{}{}
	}
	for id := range favorites {
		merged[id] = struct{}{}
	}
	// Marks are kept to movies and series, already canonical.
	for _, mark := range marks {
		merged[mark.MediaItemID] = struct{}{}
	}
	return merged, nil
}

// NotInterestedMark is a movie or series the profile marked Not interested,
// and when.
type NotInterestedMark struct {
	MediaItemID string
	MarkedAt    time.Time
}

// NotInterestedMarks lists every title the profile marked Not interested,
// newest first. Under WithSignalMemo it reuses the list read earlier.
func (s *SignalReader) NotInterestedMarks(ctx context.Context, userID int, profileID string) ([]NotInterestedMark, error) {
	return memoizedSignal(ctx, userID, profileID, func(p *profileSignals) *signalRead[[]NotInterestedMark] { return &p.notInterested }, func() ([]NotInterestedMark, error) {
		return s.readNotInterestedMarks(ctx, userID, profileID)
	})
}

func (s *SignalReader) readNotInterestedMarks(ctx context.Context, userID int, profileID string) ([]NotInterestedMark, error) {
	store, ok, err := s.storeForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return s.repo.GetNotInterestedMarks(ctx, userID, profileID)
	}

	var marks []NotInterestedMark
	var after *userstore.ListKey
	for {
		page, err := store.ListNotInterestedPage(ctx, profileID, after, signalPageSize)
		if err != nil {
			return nil, fmt.Errorf("list not interested marks from store: %w", err)
		}
		for _, e := range page {
			marks = append(marks, NotInterestedMark{MediaItemID: e.MediaItemID, MarkedAt: parseSignalTime(e.AddedAt, time.Time{})})
		}
		if len(page) < signalPageSize {
			return marks, nil
		}
		last := page[len(page)-1]
		after = &userstore.ListKey{AddedAt: last.AddedAt, MediaItemID: last.MediaItemID}
	}
}

// ratedItemLister lists every rating of a profile. *catalog.RatingsRepo
// implements it.
type ratedItemLister interface {
	ListAll(ctx context.Context, userID int, profileID string) ([]catalog.UserRating, error)
}

// BuildExclusionSet returns the canonical IDs the rows built for the profile
// leave out: RecommendationExclusionSet, every title the profile rated, as
// SimilarUsersLiked leaves out, and every title it abandoned by now (see
// AbandonedItemIDs). A title the profile already judged is not news to it,
// and one it rated well would otherwise lead its own row, being nearest the
// taste vector it weighs most in. With no ratings lister rated titles stay.
func (s *SignalReader) BuildExclusionSet(ctx context.Context, ratings ratedItemLister, userID int, profileID string, now time.Time) (map[string]struct{}, error) {
	excluded, err := s.RecommendationExclusionSet(ctx, userID, profileID)
	if err != nil {
		return nil, err
	}
	abandoned, err := s.AbandonedItemIDs(ctx, userID, profileID, now)
	if err != nil {
		return nil, fmt.Errorf("read abandoned titles: %w", err)
	}
	maps.Copy(excluded, abandoned)
	if ratings == nil {
		return excluded, nil
	}
	rated, err := ratings.ListAll(ctx, userID, profileID)
	if err != nil {
		return nil, fmt.Errorf("list rated titles: %w", err)
	}
	ratedIDs := make([]string, len(rated))
	for i, rating := range rated {
		ratedIDs[i] = rating.MediaItemID
	}
	canonical, err := s.canonicalRatedItemIDs(ctx, ratedIDs)
	if err != nil {
		return nil, err
	}
	maps.Copy(excluded, canonical)
	return excluded, nil
}

// canonicalRatedItemIDs resolves the IDs of rated titles to the canonical IDs
// rows hold: a rated episode stands for its series, as a watched one does.
func (s *SignalReader) canonicalRatedItemIDs(ctx context.Context, ratedIDs []string) (map[string]struct{}, error) {
	canonical, err := s.repo.ResolveCanonicalItemIDSet(ctx, ratedIDs)
	if err != nil {
		return nil, fmt.Errorf("resolve rated item IDs: %w", err)
	}
	return canonical, nil
}

// AbandonedItemIDs returns the canonical IDs of the titles the profile
// abandoned by now: progress below lowProgressThreshold left untouched for
// abandonedProgressAge, which its taste profile counts as a dislike (see
// implicitWatchWeight). An abandoned episode stands for its series, as a
// watched one does.
func (s *SignalReader) AbandonedItemIDs(ctx context.Context, userID int, profileID string, now time.Time) (map[string]struct{}, error) {
	var ids []string
	collect := func(progress []WatchProgressRow) error {
		for _, wp := range progress {
			if weight, ok := implicitWatchWeight(wp, now); ok && weight == WeightWatchLow {
				ids = append(ids, wp.MediaItemID)
			}
		}
		return nil
	}
	if err := s.EachWatchProgressPage(ctx, userID, profileID, collect); err != nil {
		return nil, err
	}
	ebooks, err := s.EbookProgress(ctx, userID, profileID)
	if err != nil {
		return nil, err
	}
	_ = collect(ebooks)
	if len(ids) == 0 {
		return map[string]struct{}{}, nil
	}
	return s.repo.ResolveCanonicalItemIDSet(ctx, ids)
}

// favoriteItemIDs lists every content ID the profile has favorited.
func (s *SignalReader) favoriteItemIDs(ctx context.Context, userID int, profileID string) ([]string, error) {
	store, ok, err := s.storeForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return s.repo.GetFavoriteItemIDs(ctx, userID, profileID)
	}

	var ids []string
	var after *userstore.ListKey
	for {
		page, err := store.ListFavoritesPage(ctx, profileID, after, signalPageSize)
		if err != nil {
			return nil, fmt.Errorf("list favorites from store: %w", err)
		}
		for _, f := range page {
			ids = append(ids, f.MediaItemID)
		}
		if len(page) < signalPageSize {
			return ids, nil
		}
		last := page[len(page)-1]
		after = &userstore.ListKey{AddedAt: last.AddedAt, MediaItemID: last.MediaItemID}
	}
}

// EbookProgress returns the profile's ebook reading progress when it has a
// user store.
func (s *SignalReader) EbookProgress(ctx context.Context, userID int, profileID string) ([]WatchProgressRow, error) {
	if _, ok, err := s.storeForUser(ctx, userID); err != nil || !ok {
		return nil, err
	}
	return s.repo.GetEbookReaderProgressForUser(ctx, userID, profileID)
}

// EachWatchProgressPage calls page with every watch progress row of the
// profile, a page at a time; EbookProgress has the rest of what it consumed.
// page must not keep the slice.
func (s *SignalReader) EachWatchProgressPage(ctx context.Context, userID int, profileID string, page func([]WatchProgressRow) error) error {
	_, ok, err := s.storeForUser(ctx, userID)
	if err != nil {
		return err
	}
	if !ok {
		return s.repo.EachWatchProgressPage(ctx, userID, profileID, page)
	}
	return s.repo.EachWatchProgressPage(ctx, userID, profileID, func(rows []WatchProgressRow) error {
		// The store reports whole seconds; cut the column's microseconds the
		// same way, so the rows decay and age as the store's own reads do.
		for i := range rows {
			rows[i].UpdatedAt = rows[i].UpdatedAt.UTC().Truncate(time.Second)
		}
		return page(rows)
	})
}

// RecentCompletedItemIDs returns the canonical IDs of the profile's most
// recently completed titles that are still in the catalog and of
// recommendableMediaTypes, newest first. Completions of deleted items and of
// other types, such as a finished audiobook, are skipped, so they never become
// anchors. The reads and the worker both choose anchors from this list.
func (s *SignalReader) RecentCompletedItemIDs(ctx context.Context, userID int, profileID string, limit int) ([]string, error) {
	if limit <= 0 {
		return []string{}, nil
	}
	return s.repo.GetRecentCompletedItemIDs(ctx, userID, profileID, limit)
}

// Because You Watched anchors on the profile's latest completions.
const (
	// BecauseYouWatchedAnchors is how many anchors a profile's Because You
	// Watched rows are read for, and how many each library gets built.
	BecauseYouWatchedAnchors = 3
	// recentAnchorLimit is how many of the latest completions the anchors
	// of a read that limits no library are chosen from, so disliked ones can
	// be passed over.
	recentAnchorLimit = 10
	// anchorCandidateLimit is how many of the latest completions a read
	// limited to some libraries, and the worker, choose anchors from, so a
	// library keeps anchors while the profile watches another library.
	anchorCandidateLimit = 50
)

// itemRatingReader reads a profile's ratings (scores, 1 to 10) of the given
// items, keyed by item. *catalog.RatingsRepo implements it.
type itemRatingReader interface {
	ListForItems(ctx context.Context, userID int, profileID string, itemIDs []string) (map[string]int, error)
}

// anchorItemIDs returns up to n Because You Watched anchors for the profile:
// the first n of its anchorCandidates among the latest recentAnchorLimit
// completions. They are the first n of the worker's deeper candidates too.
func anchorItemIDs(ctx context.Context, signals *SignalReader, ratings itemRatingReader, userID int, profileID string, n int) ([]string, error) {
	if n <= 0 {
		return []string{}, nil
	}
	candidates, err := anchorCandidates(ctx, signals, ratings, userID, profileID, max(n, recentAnchorLimit))
	if err != nil {
		return nil, err
	}
	return candidates[:min(n, len(candidates))], nil
}

// anchorCandidates returns the titles Because You Watched rows may anchor on:
// the profile's most recently completed titles of recommendableMediaTypes
// still in the catalog, newest first, of the latest limit, leaving out those
// it marked Not interested or rated DislikedScoreMax or lower. A row headed
// "Because You Watched" a title the profile disliked contradicts its taste.
// With no ratings reader rated titles stay. The
// worker, the Reader and Watch Tonight all choose anchors from these, since a
// read can only use an anchor whose row the worker cached.
func anchorCandidates(ctx context.Context, signals *SignalReader, ratings itemRatingReader, userID int, profileID string, limit int) ([]string, error) {
	recent, err := signals.RecentCompletedItemIDs(ctx, userID, profileID, limit)
	if err != nil {
		return nil, err
	}
	if len(recent) > 0 {
		marks, err := signals.NotInterestedMarks(ctx, userID, profileID)
		if err != nil {
			return nil, fmt.Errorf("read not interested marks: %w", err)
		}
		marked := make(map[string]struct{}, len(marks))
		for _, m := range marks {
			marked[m.MediaItemID] = struct{}{}
		}
		recent = slices.DeleteFunc(slices.Clone(recent), func(id string) bool {
			_, ok := marked[id]
			return ok
		})
	}
	if ratings != nil && len(recent) > 0 {
		rated, err := ratings.ListForItems(ctx, userID, profileID, recent)
		if err != nil {
			return nil, fmt.Errorf("read ratings of recent completions: %w", err)
		}
		liked := make([]string, 0, len(recent))
		for _, id := range recent {
			if rating, ok := rated[id]; ok && rating <= DislikedScoreMax {
				continue
			}
			liked = append(liked, id)
		}
		recent = liked
	}
	return recent, nil
}

// libraryAnchorItemIDs returns the candidates, newest first as given, that
// are among the first n overall or among the first n of a library they are
// in (libraries maps a candidate to its libraries). A candidate in one of
// disabled is hidden from every read, so it takes no library's place. The
// worker builds rows for these, so a section scoped to any set of libraries
// finds a row for each of its first n anchors: a title among the first n in a
// scope is among the first n of its own library in that scope.
func libraryAnchorItemIDs(candidates []string, libraries map[string][]int, disabled []int, n int) []string {
	perLibrary := make(map[int]int)
	anchors := make([]string, 0, min(n, len(candidates)))
	for i, id := range candidates {
		keep := i < n
		if slices.ContainsFunc(libraries[id], func(library int) bool { return slices.Contains(disabled, library) }) {
			if keep {
				anchors = append(anchors, id)
			}
			continue
		}
		for _, library := range libraries[id] {
			if perLibrary[library] < n {
				keep = true
			}
			perLibrary[library]++
		}
		if keep {
			anchors = append(anchors, id)
		}
	}
	return anchors
}

// RewatchCounts returns the items the profile completed at least twice, in
// media item ID order, counting every visible completed play in its history.
func (s *SignalReader) RewatchCounts(ctx context.Context, userID int, profileID string) ([]RewatchCount, error) {
	return s.repo.GetRewatchCounts(ctx, userID, profileID)
}
