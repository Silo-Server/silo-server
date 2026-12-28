package library

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	contract "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
)

const (
	mediaMovie  = contract.MediaMovie
	mediaSeries = contract.MediaSeries
)

// Tracked reports whether titles of this media type are found in the library.
// A podcast's or manga's files belong to its episodes or chapters, which
// nothing here reads, and any other type has no libraries.
func Tracked(mediaType string) bool {
	switch mediaType {
	case mediaMovie, mediaSeries, contract.MediaAudiobook, contract.MediaEbook:
		return true
	}
	return false
}

// ErrHalfPerson reports a call that names an account or a profile alone. The
// answer must not fall back to the whole server.
var ErrHalfPerson = errors.New("account_id and profile_id go together")

// Scopes resolves what a profile may see. *access.Resolver implements it.
type Scopes interface {
	Resolve(ctx context.Context, input access.ResolveInput) (access.Scope, error)
}

// Facts answers GetLibraryFacts.
type Facts struct {
	pool   *pgxpool.Pool
	scopes Scopes
}

// NewFacts creates the reader. scopes should be the resolver catalog requests
// use, so a plugin never learns of a title its viewer could not open.
func NewFacts(pool *pgxpool.Pool, scopes Scopes) *Facts {
	return &Facts{pool: pool, scopes: scopes}
}

// GetLibraryFacts reports, for each title in order, the files present in
// enabled libraries. A title is found by any of its external IDs, and every
// catalog item that is this title counts. With an account and profile the
// answer covers only what that profile may see; for someone who does not
// exist that is nothing.
//
// Without a person it also says of which titles the plugin, owner, knows a copy
// that is missing and that the Watcher has not told it is gone.
//
// It runs at most eight queries whatever the number of titles, beside
// resolving the person's access.
func (f *Facts) GetLibraryFacts(ctx context.Context, owner requestsystem.Owner, req *pluginv1.GetLibraryFactsRequest) (*pluginv1.GetLibraryFactsResponse, error) {
	titles := req.GetTitles()
	if len(titles) > contract.MaxFactTitles {
		return nil, requestsystem.ErrTooMany
	}
	if (req.GetAccountId() == "") != (req.GetProfileId() == "") {
		return nil, ErrHalfPerson
	}
	response := &pluginv1.GetLibraryFactsResponse{Titles: make([]*pluginv1.LibraryTitleFacts, len(titles))}
	for i := range titles {
		response.Titles[i] = &pluginv1.LibraryTitleFacts{Untracked: !Tracked(titles[i].GetMediaType())}
	}
	var viewer *access.Scope
	if req.GetAccountId() != "" {
		// An ID that is no number is 0, which names nobody.
		account, _ := strconv.Atoi(req.GetAccountId())
		// Before the transaction: the resolver reads through the pool.
		var err error
		viewer, err = ScopeOf(ctx, f.pool, f.scopes, requestsystem.Person{AccountID: account, ProfileID: req.GetProfileId()})
		if err != nil {
			return nil, err
		}
		if viewer == nil {
			return response, nil
		}
	}
	err := pgx.BeginTxFunc(ctx, f.pool, snapshot, func(tx pgx.Tx) error {
		holdings, err := read(ctx, tx, titles, viewer)
		if err != nil {
			return err
		}
		for i := range holdings {
			response.Titles[i] = holdings[i].facts()
		}
		if viewer != nil {
			return nil
		}
		unsettled, err := settling(ctx, tx, owner, titles, holdings)
		for i := range unsettled {
			response.Titles[i].Settling = unsettled[i]
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return response, nil
}

// settling reports the titles of which the plugin was told a copy that is
// neither there nor replaced. The Watcher takes a copy out of what it told in
// the transaction that records the loss, so the plugin reads a removal as
// settled from its event on.
func settling(ctx context.Context, tx pgx.Tx, owner requestsystem.Owner, titles []*pluginv1.RequestTitle, holdings []*holding) ([]bool, error) {
	asked := map[string][]int{} // title key to the titles with it
	for i, title := range titles {
		for _, key := range requestsystem.TitleKeys(title) {
			asked[key] = append(asked[key], i)
		}
	}
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT r.title_keys, l.reported, l.arrived
		FROM request_system_records r
		JOIN request_system_library l ON l.plugin_id = r.plugin_id AND l.capability_id = r.capability_id
			AND l.title = md5(array_to_string(r.title_keys, E'\n'))
		WHERE r.plugin_id = $1 AND r.capability_id = $2 AND r.title_keys && $3`,
		owner.PluginID, owner.CapabilityID, slices.Collect(maps.Keys(asked)))
	if err != nil {
		return nil, fmt.Errorf("reading what a request plugin knows: %w", err)
	}
	type row struct {
		Keys, Reported []string
		Arrived        []byte
	}
	known, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	if err != nil {
		return nil, fmt.Errorf("reading what a request plugin knows: %w", err)
	}
	out := make([]bool, len(titles))
	for _, r := range known {
		reported, err := parseCopies(r.Reported)
		if err != nil {
			return nil, err
		}
		arrived, err := parseTimes(r.Arrived)
		if err != nil {
			return nil, err
		}
		for _, key := range r.Keys {
			for _, i := range asked[key] {
				out[i] = out[i] || lacks(holdings[i].copies, reported, arrived)
			}
		}
	}
	return out, nil
}

// lacks reports whether a copy the plugin was told of is neither present nor
// replaced.
func lacks(present, reported copies, arrived map[copyOf]time.Time) bool {
	for old := range reported {
		if !present[old] && !replaced(old, present, arrived) {
			return true
		}
	}
	return false
}

// FindFor returns the catalog item a viewer opens for a title, "" when none
// of its files is there for them.
func FindFor(ctx context.Context, pool *pgxpool.Pool, title *pluginv1.RequestTitle, viewer *access.Scope) (string, error) {
	item := ""
	err := pgx.BeginTxFunc(ctx, pool, snapshot, func(tx pgx.Tx) error {
		holdings, err := read(ctx, tx, []*pluginv1.RequestTitle{title}, viewer)
		if err != nil {
			return err
		}
		item = holdings[0].playable
		return nil
	})
	return item, err
}

// snapshot lets several queries see one state, so an item merged between two
// of them is not lost.
var snapshot = pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}

// ScopeOf returns what a profile may see now, or nil for a person who
// does not exist. A scope it could not work out in full is an error, never a
// wider answer.
func ScopeOf(ctx context.Context, db querier, scopes Scopes, person requestsystem.Person) (*access.Scope, error) {
	// The resolver answers a missing account with a plain error.
	var exists bool
	if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM user_profiles WHERE user_id = $1 AND id = $2)`,
		person.AccountID, person.ProfileID).Scan(&exists); err != nil {
		return nil, fmt.Errorf("reading a requester: %w", err)
	}
	if !exists {
		return nil, nil
	}
	scope, err := scopes.Resolve(ctx, access.ResolveInput{UserID: person.AccountID, ProfileID: person.ProfileID, SkipPINVerification: true})
	switch {
	case errors.Is(err, access.ErrProfileNotFound), errors.Is(err, access.ErrProfileUnverified):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("resolving a requester's access: %w", err)
	case scope.PreferencesDegraded:
		// It lacks the libraries the profile hid.
		return nil, errors.New("resolving a requester's access: viewer preferences are unavailable")
	}
	return &scope, nil
}

// querier is the pool or a transaction.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// episode is an episode of a title, from every catalog item that is the title.
type episode struct {
	airDate string
	files   []*pluginv1.LibraryFileFacts
}

type place struct{ season, episode int32 }

// holding is what the library has of one title.
type holding struct {
	mediaType string
	items     []string // the catalog items it was found as, sorted
	playable  string   // the first of them that has a file
	// files are a movie's or a book's, or a series' that no episode is known for
	// yet.
	files        []*pluginv1.LibraryFileFacts
	episodes     map[place]*episode
	episodeStamp int64   // watcher only
	withheld     []place // aired episodes listed outside the profile's libraries
	incomplete   bool    // an episode list with known gaps
	copies       copies  // the same files as the Watcher counts them
}

func (h *holding) facts() *pluginv1.LibraryTitleFacts {
	out := &pluginv1.LibraryTitleFacts{Present: len(h.files) > 0, Untracked: !Tracked(h.mediaType)}
	if h.mediaType != mediaSeries {
		out.Files = h.files
		return out
	}
	// A series nothing of which is visible says nothing about its seasons.
	for _, e := range h.episodes {
		out.Present = out.Present || len(e.files) > 0
	}
	if !out.Present {
		return out
	}
	out.EpisodeMetadataIncomplete = h.incomplete || slices.ContainsFunc(h.withheld, func(at place) bool { return h.episodes[at] == nil })
	for _, at := range slices.SortedFunc(maps.Keys(h.episodes), func(a, b place) int {
		return cmp.Or(cmp.Compare(a.season, b.season), cmp.Compare(a.episode, b.episode))
	}) {
		if len(out.Seasons) == 0 || out.Seasons[len(out.Seasons)-1].Number != at.season {
			out.Seasons = append(out.Seasons, &pluginv1.LibrarySeasonFacts{Number: at.season})
		}
		season := out.Seasons[len(out.Seasons)-1]
		season.Episodes = append(season.Episodes, &pluginv1.LibraryEpisodeFacts{
			Number: at.episode, AirDate: h.episodes[at].airDate, Files: h.episodes[at].files,
		})
	}
	return out
}

// read returns what the library holds of each title for a viewer, or for the
// whole server without one.
func read(ctx context.Context, tx pgx.Tx, titles []*pluginv1.RequestTitle, viewer *access.Scope) ([]*holding, error) {
	out, err := resolve(ctx, tx, titles, true)
	if err != nil {
		return nil, err
	}
	owners := ownersOf(out)
	var hidden []string
	filter := catalog.AccessFilter{}
	if viewer != nil {
		visible, err := catalog.FilterAccessibleContentIDsInTransaction(ctx, tx, itemsOf(out, ""),
			viewer.AllowedLibraryIDs, viewer.DisabledLibraryIDs, viewer.MaturityLimits)
		if err != nil {
			return nil, fmt.Errorf("checking a requester's access: %w", err)
		}
		for _, h := range out {
			// Multiple catalog items can cover different seasons of the same
			// series. Compare their episode lists, but only fetch visible files.
			if h.mediaType == mediaSeries && len(h.items) > 1 && slices.ContainsFunc(h.items, func(id string) bool { return visible[id] }) {
				for _, id := range h.items {
					if !visible[id] {
						hidden = append(hidden, id)
					}
				}
			}
			h.items = slices.DeleteFunc(h.items, func(id string) bool { return !visible[id] })
		}
		filter = catalog.AccessFilter{
			AllowedLibraryIDs: viewer.AllowedLibraryIDs, DisabledLibraryIDs: viewer.DisabledLibraryIDs,
			MaxPlaybackQuality: viewer.MaxPlaybackQuality,
		}
	}

	series := itemsOf(out, mediaSeries)
	if err := readEpisodes(ctx, tx, append(series, hidden...), owners); err != nil {
		return nil, err
	}
	found, err := files(ctx, tx, itemsOf(out, ""), series, enabledLibraries, filter)
	if err != nil {
		return nil, err
	}
	for _, file := range found {
		facts := &pluginv1.LibraryFileFacts{Height: file.height, AudioLanguages: file.languages}
		for _, h := range owners[file.item] {
			h.copies[file.copyOf()] = true
			if h.playable == "" || file.item < h.playable {
				h.playable = file.item
			}
			if file.episode == nil {
				h.files = append(h.files, facts)
				continue
			}
			e := h.at(*file.episode)
			e.airDate = cmp.Or(e.airDate, file.airDate)
			e.files = append(e.files, facts)
		}
	}
	return out, nil
}

// readEpisodes checks for the same gaps as the catalog's series badges.
// Unlisted episodes appear only through their files.
func readEpisodes(ctx context.Context, db querier, series []string, owners map[string][]*holding) error {
	if len(series) == 0 {
		return nil
	}
	rows, err := db.Query(ctx, `
		WITH incomplete AS (`+catalog.EpisodeMetadataIncompleteSQL+`)
		SELECT content_id, true, 0, 0, '' FROM incomplete
		UNION ALL
		SELECT series_id, false, season_number, episode_number, COALESCE(air_date::text, '')
		FROM episodes WHERE series_id = ANY($1) AND NOT unlisted`, series)
	if err != nil {
		return fmt.Errorf("reading requested episodes: %w", err)
	}
	defer rows.Close()
	today := time.Now().UTC().Format(time.DateOnly)
	for rows.Next() {
		var item, date string
		var gap bool
		var at place
		if err := rows.Scan(&item, &gap, &at.season, &at.episode, &date); err != nil {
			return fmt.Errorf("reading requested episode: %w", err)
		}
		for _, h := range owners[item] {
			if gap {
				h.incomplete = true
				continue
			}
			if !slices.Contains(h.items, item) {
				if at.season > 0 && date != "" && date <= today {
					h.withheld = append(h.withheld, at)
				}
				continue
			}
			known := h.at(at)
			known.airDate = cmp.Or(known.airDate, date)
		}
	}
	return rows.Err()
}

func (h *holding) at(at place) *episode {
	if h.episodes[at] == nil {
		if h.episodes == nil {
			h.episodes = map[place]*episode{}
		}
		h.episodes[at] = &episode{}
	}
	return h.episodes[at]
}

// resolve finds the catalog items of each title by any of its external IDs,
// in enabled libraries or in disabled ones, under the identity rules the
// built-in request system uses: an item whose own IDs name another title is
// not a match. A type that is not Tracked has none.
func resolve(ctx context.Context, db querier, titles []*pluginv1.RequestTitle, enabled bool) ([]*holding, error) {
	out := make([]*holding, len(titles))
	var aliases, books []catalog.ProviderAlias
	for i, title := range titles {
		out[i] = &holding{mediaType: title.GetMediaType(), copies: copies{}}
		if !Tracked(out[i].mediaType) {
			continue
		}
		into := &books
		if requestsystem.LooksUp(out[i].mediaType) {
			into = &aliases
		}
		for provider, id := range title.GetExternalIds() {
			*into = append(*into, catalog.ProviderAlias{Key: int64(i), MediaType: title.GetMediaType(), Provider: provider, ProviderID: id})
		}
	}
	find := catalog.ResolveProviderAliasesOn
	if !enabled {
		find = catalog.ResolveDisabledProviderAliasesOn
	}
	items, err := find(ctx, db, aliases)
	if err != nil {
		return nil, fmt.Errorf("finding requested titles: %w", err)
	}
	for i, ids := range items {
		out[i].items = slices.Compact(slices.Sorted(slices.Values(ids)))
	}
	if items, err = catalog.ResolveProviderIDsOn(ctx, db, books, enabled); err != nil {
		return nil, fmt.Errorf("finding requested titles: %w", err)
	}
	for i, ids := range items {
		out[i].items = ids
	}
	return out, nil
}

// itemsOf returns the catalog items of these titles, of one media type or all.
func itemsOf(holdings []*holding, mediaType string) []string {
	ids := []string{}
	for _, h := range holdings {
		if mediaType == "" || h.mediaType == mediaType {
			ids = append(ids, h.items...)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func ownersOf(holdings []*holding) map[string][]*holding {
	owners := make(map[string][]*holding, len(holdings))
	for _, h := range holdings {
		for _, id := range h.items {
			owners[id] = append(owners[id], h)
		}
	}
	return owners
}

// file is one present file and what it is a copy of.
type file struct {
	item      string // movie, series or book
	episode   *place // nil for all but a series, and for a file of no known episode
	airDate   string
	height    int32
	languages []string
}

const (
	enabledLibraries  = "mf.media_folder_id = ANY(ARRAY(SELECT id FROM media_folders WHERE enabled))"
	disabledLibraries = "mf.media_folder_id = ANY(ARRAY(SELECT id FROM media_folders WHERE NOT enabled))"
)

// files returns the present files of catalog items. series names those among
// items that are series. An episode has the files linked to it and the
// multi-episode files that span it.
func files(ctx context.Context, db querier, items, series []string, libraries string, filter catalog.AccessFilter) ([]file, error) {
	if len(items) == 0 {
		return nil, nil
	}
	conditions, args := catalog.MediaFileAccessSQL("mf", filter, []any{items})
	where := strings.Join(append(conditions, "mf.missing_since IS NULL", libraries), " AND ")
	out, _, err := collectFiles(ctx, db, `
		SELECT mf.content_id, NULL::int, NULL::int, '', COALESCE(mf.resolution, ''), COALESCE(mf.audio_language_codes, '{}'), false
		FROM media_files mf
		WHERE mf.content_id = ANY($1) AND mf.episode_id IS NULL AND mf.extra_id IS NULL AND `+where, args)
	if err != nil || len(series) == 0 {
		return out, err
	}

	args[0] = series
	linked, spanning, err := collectFiles(ctx, db, `
		SELECT e.series_id, e.season_number, e.episode_number, COALESCE(e.air_date::text, ''),
			COALESCE(mf.resolution, ''), COALESCE(mf.audio_language_codes, '{}'), COALESCE(mf.multi_episode_end > mf.multi_episode_start, false)
		FROM episodes e JOIN media_files mf ON mf.episode_id = e.content_id
		WHERE e.series_id = ANY($1) AND `+where, args)
	if err != nil {
		return nil, err
	}
	out = append(out, linked...)
	if len(spanning) == 0 {
		return out, nil
	}
	// Few series have such files, and finding what they span is dear, so only
	// those are asked about. This is the rule playback and badges use.
	var candidates []string
	if err := db.QueryRow(ctx, `SELECT COALESCE(array_agg(content_id), '{}') FROM episodes WHERE series_id = ANY($1)`, spanning).Scan(&candidates); err != nil {
		return nil, fmt.Errorf("reading episodes of multi-episode files: %w", err)
	}
	args[0] = candidates
	spanned, _, err := collectFiles(ctx, db, `
		SELECT e.series_id, e.season_number, e.episode_number, COALESCE(e.air_date::text, ''),
			COALESCE(mf.resolution, ''), COALESCE(mf.audio_language_codes, '{}'), false
		FROM (`+catalog.ServedEpisodeFilesSQL+`) served(episode_id, file_id)
		JOIN episodes e ON e.content_id = served.episode_id
		JOIN media_files mf ON mf.id = served.file_id AND mf.episode_id <> e.content_id
		WHERE `+where, args)
	return append(out, spanned...), err
}

// collectFiles reads one files query, and which series have files that span
// episodes.
func collectFiles(ctx context.Context, db querier, query string, args []any) (out []file, spanning []string, err error) {
	rows, err := db.Query(ctx, query, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("reading requested files: %w", err)
	}
	out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (file, error) {
		var f file
		var season, number *int32
		var resolution string
		var spans bool
		if err := row.Scan(&f.item, &season, &number, &f.airDate, &resolution, &f.languages, &spans); err != nil {
			return file{}, err
		}
		if season != nil && number != nil {
			f.episode = &place{*season, *number}
		}
		f.height = heightOf(resolution)
		slices.Sort(f.languages)
		f.languages = slices.Compact(f.languages)
		if spans && !slices.Contains(spanning, f.item) {
			spanning = append(spanning, f.item)
		}
		return f, nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("reading requested files: %w", err)
	}
	return out, spanning, nil
}

// heightOf turns the scanner's resolution label into lines. The label, not
// the frame's own height: a widescreen 4K film has 1600 lines and is 2160p.
func heightOf(resolution string) int32 {
	n, err := strconv.ParseInt(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(resolution)), "p"), 10, 32)
	if err != nil || n < 0 {
		return 0
	}
	return int32(n)
}
