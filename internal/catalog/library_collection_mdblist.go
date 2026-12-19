package catalog

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/collectionutil"
	"github.com/Silo-Server/silo-server/internal/mdblist"
)

// errMDBListEmptyFeedNeedsKey is the sync's answer when MDBList's public feed
// lists nothing and the server has no key to ask the API. The empty feed says
// nothing about the list, so the sync ends in this warning and keeps the
// members a key synced before. Stored runs carry this text and
// SyncMessageReason matches it exactly: rewording it drops the reason from
// every run already stored.
var errMDBListEmptyFeedNeedsKey = errors.New("MDBList's public feed lists nothing for this list. A list of episodes or seasons syncs only with an MDBList API key; add one in Settings › Providers")

// mdblistPrivateListKeyHint ends the message of a private list's sync on a
// server without an MDBList key. SyncMessageReason matches stored messages by
// this suffix: rewording it drops the reason from every run already stored.
const mdblistPrivateListKeyHint = ". To sync a private list, add an MDBList API key from the account that owns it in Settings › Providers"

// SyncReasonMDBListAPIKeyRequired is the reason of a sync that read nothing
// because the list syncs only with an MDBList API key the server lacks.
const SyncReasonMDBListAPIKeyRequired = "mdblist_api_key_required" //nolint:gosec // A reason code that names a key, not a credential.

// SyncMessageReason returns the reason code a stored sync message carries,
// for clients that show it in their own words, or "" when it carries none.
func SyncMessageReason(message string) string {
	if message == errMDBListEmptyFeedNeedsKey.Error() || strings.HasSuffix(message, mdblistPrivateListKeyHint) {
		return SyncReasonMDBListAPIKeyRequired
	}
	return ""
}

// ErrMDBListLinkInvalid is MDBListLinkNeedsKey's answer for a link that is
// not an MDBList list page.
var ErrMDBListLinkInvalid = errors.New("not an MDBList list link")

// MDBListLinkNeedsKey reports whether a server collection following listURL
// would sync only with an MDBList API key the server lacks: MDBList's public
// feed refuses the list, as it does a private one, or lists nothing, as it
// does a list of episodes or seasons. The feed answers a list that is simply
// empty the same way, so true means the list may need a key. It reads one
// feed entry, and nothing when the server has a key or the link names no list
// the API reads, such as an external list, which no key helps.
func (s *LibraryCollectionService) MDBListLinkNeedsKey(ctx context.Context, listURL string) (bool, error) {
	if _, err := collectionutil.CanonicalMDBListURL(listURL); err != nil {
		return false, fmt.Errorf("%w: %w", ErrMDBListLinkInvalid, err)
	}
	if _, ok := collectionutil.ParseMDBListRef(listURL); !ok {
		return false, nil
	}
	if s.MDBList != nil && s.MDBList.Configured() {
		return false, nil
	}
	entries, err := collectionutil.FetchMDBListJSON[collectionutil.MDBListEntry](ctx, s.httpClient, listURL, 1)
	if feedErr, ok := errors.AsType[*collectionutil.MDBListFeedError](err); ok && feedErr != nil {
		return true, nil //nolint:nilerr // A refused feed is the answer: the list is private.
	}
	if err != nil {
		return false, err
	}
	return len(entries) == 0, nil
}

// readMDBListWithServerKey reads a list the public feed refused or answered
// empty through the MDBList API with the server's key, so an admin's private
// list, or a list of episodes or seasons, can sync.
// Its errors are the messages the sync stores, which say what to change.
func (s *LibraryCollectionService) readMDBListWithServerKey(ctx context.Context, ref collectionutil.MDBListRef, maxEntries int, feedErr *collectionutil.MDBListFeedError) ([]collectionutil.MDBListEntry, error) {
	noKey := func() error {
		if feedErr == nil {
			// The feed answered empty, as it does for a list of episodes
			// or seasons, which only the API returns.
			return errMDBListEmptyFeedNeedsKey
		}
		return fmt.Errorf("%w"+mdblistPrivateListKeyHint, feedErr)
	}
	if s.MDBList == nil || !s.MDBList.Configured() {
		return nil, noKey()
	}
	entries, err := s.MDBList.ListItems(ctx, ref, maxEntries)
	if err == nil {
		return entries, nil
	}
	// The key can be cleared between the check above and the read.
	if errors.Is(err, mdblist.ErrNotConfigured) {
		return nil, noKey()
	}
	var readErr *collectionutil.MDBListReadError
	if !errors.As(err, &readErr) {
		return nil, err
	}
	switch readErr.Kind {
	case collectionutil.MDBListKeyRejected:
		return nil, errors.New("MDBList rejected the server's MDBList API key. Check it in Settings › Providers")
	case collectionutil.MDBListRateLimited:
		return nil, errors.New("the server's MDBList API key has used up its daily MDBList limit. The next sync tries again")
	default:
		return nil, fmt.Errorf("%w. The server's MDBList API key can't read this list; if it is private, use a key from the account that owns it in Settings › Providers", readErr)
	}
}

// mdblistMember is the catalog episode or season an MDBList entry names.
type mdblistMember struct {
	id   string
	kind string
}

// matchMDBListEpisodesAndSeasons maps the index of each episode or season
// entry that names one in the catalog to it. MDBList names them by their own
// TMDB ID, which finds them however the library numbers the series, and by
// their show's TMDB ID and TMDB's numbers, which are the provider numbers of
// a series matched with TMDB; a season's number is its own.
func (s *LibraryCollectionService) matchMDBListEpisodesAndSeasons(ctx context.Context, entries []collectionutil.MDBListEntry) (map[int]mdblistMember, error) {
	var shows ExternalIDBatch
	for _, entry := range entries {
		switch {
		case entry.Episode != nil:
			shows.TMDBIDs = append(shows.TMDBIDs, strconv.Itoa(entry.Episode.ShowTMDBID))
		case entry.Season != nil:
			shows.TMDBIDs = append(shows.TMDBIDs, strconv.Itoa(entry.Season.ShowTMDBID))
		}
	}
	if len(shows.TMDBIDs) == 0 || s.episodes == nil || s.seasons == nil {
		return nil, nil
	}
	seriesLookup, err := s.items.GetByExternalIDs(ctx, shows, "series")
	if err != nil {
		return nil, err
	}
	episodeRefs := make(map[int]EpisodeProviderNumber)
	seasonRefs := make(map[int]SeasonNumber)
	var episodeList []EpisodeProviderNumber
	var seasonList []SeasonNumber
	for index, entry := range entries {
		switch {
		case entry.Episode != nil:
			seriesID := seriesLookup.ByTMDB[strconv.Itoa(entry.Episode.ShowTMDBID)]
			if seriesID == "" {
				continue
			}
			ref := EpisodeProviderNumber{SeriesID: seriesID, Season: entry.Episode.Season, Episode: entry.Episode.Episode, TMDBID: positiveIDString(entry.Episode.TMDBID)}
			episodeRefs[index] = ref
			episodeList = append(episodeList, ref)
		case entry.Season != nil:
			seriesID := seriesLookup.ByTMDB[strconv.Itoa(entry.Season.ShowTMDBID)]
			if seriesID == "" {
				continue
			}
			ref := SeasonNumber{SeriesID: seriesID, Season: entry.Season.Season, TMDBID: positiveIDString(entry.Season.TMDBID)}
			seasonRefs[index] = ref
			seasonList = append(seasonList, ref)
		}
	}
	episodes, err := s.episodes.ListByProviderNumbers(ctx, episodeList)
	if err != nil {
		return nil, err
	}
	seasons, err := s.seasons.ListIDsByNumbers(ctx, seasonList)
	if err != nil {
		return nil, err
	}
	members := make(map[int]mdblistMember, len(episodes)+len(seasons))
	for index, ref := range episodeRefs {
		if id := episodes[ref]; id != "" {
			members[index] = mdblistMember{id: id, kind: CollectionMemberEpisode}
		}
	}
	for index, ref := range seasonRefs {
		if id := seasons[ref]; id != "" {
			members[index] = mdblistMember{id: id, kind: CollectionMemberSeason}
		}
	}
	return members, nil
}
