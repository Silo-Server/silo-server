package metadata

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/contentid"
)

// providerStructure is what one provider returned for a series' seasons and
// episodes in one refresh, in chain order.
type providerStructure struct {
	slug string
	// local marks a provider that reads the library's own files (NFO). Its
	// numbers are the files' numbers, so it merges by number with any order.
	local bool
	// failed marks a provider whose seasons or episodes call failed for a
	// reason other than not knowing the series.
	failed bool
	// seasonsAuthoritative is true when GetSeasons succeeded without error for
	// this provider in this refresh, so seasons absent from its list are known
	// not to exist in its numbering.
	seasonsAuthoritative bool
	seasons              []SeasonResult
	episodes             []EpisodeResult
}

// mergeSeriesStructure builds a series' seasons and episodes from the
// providers' results. One remote provider, the structure provider, supplies
// the seasons and the episode numbering; preferred names it. Other remote
// providers number episodes in their own order, so they only fill empty
// fields of episodes they share a provider ID with.
//
// Local providers (NFO) read the library's own files, which are numbered in
// the series' file order, not in the order it shows. With a structure their
// episodes stay out here: applyEpisodeOrder merges them by file numbers once
// those are known (mergeLocalEpisodes). Their seasons fill the structure's
// seasons with the same number and add none. With no structure, both merge
// by number.
//
// It also returns the structure provider's slug, empty when no remote
// provider numbered the series.
func mergeSeriesStructure(providers []providerStructure, episodeChain []string, preferred, language string) ([]SeasonResult, []EpisodeResult, string) {
	structure := structureProvider(providers, episodeChain, preferred)
	structureSlug := ""
	if structure != nil {
		structureSlug = structure.slug
	}

	structureSeasons := make(map[int]bool)
	if structure != nil {
		for _, season := range structure.seasons {
			structureSeasons[season.SeasonNumber] = true
		}
		for _, episode := range structure.episodes {
			structureSeasons[episode.SeasonNumber] = true
		}
	}
	seasonResults := make(map[int]*SeasonResult)
	episodeResults := make(map[episodeResultKey]*EpisodeResult)
	for i := range providers {
		p := &providers[i]
		if !p.local && p != structure {
			continue
		}
		seasons, episodes := p.seasons, p.episodes
		if p.local && structure != nil {
			seasons, episodes = nil, nil
			for _, season := range p.seasons {
				if structureSeasons[season.SeasonNumber] {
					seasons = append(seasons, season)
				}
			}
		}
		accumulateSeasonResults(seasonResults, seasons, language)
		accumulateEpisodeResults(episodeResults, episodes, language)
	}

	structureEpisodes := flattenEpisodePointers(episodeResults)
	for i := range providers {
		p := &providers[i]
		if p.local || p == structure {
			continue
		}
		for j, target := range bridgeEpisodes(structureEpisodes, p.episodes) {
			// The structure provider's numbers stand: a fill-empty merge
			// would take season 0 (specials) for an empty field.
			season, number, contentID := target.SeasonNumber, target.EpisodeNumber, target.ContentID
			mergeEpisodeInto(target, p.episodes[j], language)
			target.SeasonNumber, target.EpisodeNumber, target.ContentID = season, number, contentID
		}
	}
	return flattenSeasonResults(seasonResults), flattenEpisodeResults(episodeResults), structureSlug
}

// mergeLocalEpisodes folds the local providers' episodes (NFO, read from the
// library's own files) into the structure's episodes, in chain order as a
// merge by number would: a local provider ahead of the structure provider
// wins the text, one after it fills gaps. A local episode is numbered like its
// file, so it finds its episode by file numbers (assignFileNumbers ran). The
// structure episode keeps its numbers, provider IDs, and file and provider
// numbers.
//
// A local episode no structure episode matches is the library's own episode
// only while files read as the shown numbers (keepExtras): then it is added,
// as a merge by number adds it. Otherwise it is dropped, since its numbers
// would name a slot of the shown order that another episode may hold; the
// fallback synthesis still gives its file an episode.
func mergeLocalEpisodes(episodes []EpisodeResult, providers []providerStructure, structureSlug, language string, keepExtras bool) []EpisodeResult {
	bySlot := make(map[episodeSlot]int, len(episodes))
	for i, ep := range episodes {
		if !ep.FileNumbered {
			continue
		}
		slot := episodeSlot{ep.FileSeasonNumber, ep.FileEpisodeNumber}
		if _, taken := bySlot[slot]; !taken {
			bySlot[slot] = i
		}
	}
	structureFirst := false
	added := false
	for _, p := range providers {
		if !p.local {
			if p.slug == structureSlug {
				structureFirst = true
			}
			continue
		}
		for _, local := range p.episodes {
			slot := episodeSlot{local.SeasonNumber, local.EpisodeNumber}
			i, ok := bySlot[slot]
			if !ok {
				if !keepExtras {
					continue
				}
				extra := local
				extra.FileSeasonNumber, extra.FileEpisodeNumber, extra.FileNumbered = local.SeasonNumber, local.EpisodeNumber, true
				bySlot[slot] = len(episodes)
				episodes = append(episodes, extra)
				added = true
				continue
			}
			target := &episodes[i]
			kept := *target
			if structureFirst {
				mergeEpisodeInto(target, local, language)
			} else {
				merged := local
				mergeEpisodeInto(&merged, kept, language)
				*target = merged
			}
			target.ContentID, target.SeasonNumber, target.EpisodeNumber = kept.ContentID, kept.SeasonNumber, kept.EpisodeNumber
			target.DefaultSeasonNumber, target.DefaultEpisodeNumber = kept.DefaultSeasonNumber, kept.DefaultEpisodeNumber
			target.FileSeasonNumber, target.FileEpisodeNumber, target.FileNumbered = kept.FileSeasonNumber, kept.FileEpisodeNumber, kept.FileNumbered
			target.ProviderSeasonNumber, target.ProviderEpisodeNumber = kept.ProviderSeasonNumber, kept.ProviderEpisodeNumber
			// The structure's IDs name the episode (renumber claims, custom
			// keys); a local file's ID only fills one the structure lacks.
			ids := make(map[string]string, len(kept.ProviderIDs)+len(local.ProviderIDs))
			for key, value := range local.ProviderIDs {
				if value != "" && value != "0" {
					ids[key] = value
				}
			}
			for key, value := range kept.ProviderIDs {
				if value != "" {
					ids[key] = value
				}
			}
			target.ProviderIDs = ids
		}
	}
	if added {
		sort.SliceStable(episodes, func(i, j int) bool { return episodeBefore(&episodes[i], &episodes[j]) })
	}
	return episodes
}

// filesReadAsShown reports whether every episode's file numbers are its own
// numbers, so file names read as the numbers the series shows.
func filesReadAsShown(episodes []EpisodeResult) bool {
	for _, ep := range episodes {
		if !ep.FileNumbered || ep.FileSeasonNumber != ep.SeasonNumber || ep.FileEpisodeNumber != ep.EpisodeNumber {
			return false
		}
	}
	return true
}

type episodeStructureKey struct{}

// defaultOrderListing carries the remote structure provider chosen for a
// default-order full series refresh so persist can mark stale rows from
// another provider's numbering unlisted without renumbering or stamping
// provider_numbering.
type defaultOrderListing struct {
	slug                 string
	preferred            string
	seasonsAuthoritative bool
	loadedSeasons        []int32
}

// episodeStructure marks a full series refresh. Its order is the episode
// order the refresh fetched (orderRead), which persisting checks is still the
// series' before it writes seasons and episodes, and the renumber again under
// the series lock (errEpisodeOrderSuperseded). provider is set when that
// provider numbered the episodes, so persisting them renumbers the stored
// rows to match (renumberSeriesEpisodes). fileNumbers says the episodes carry
// their file numbers too (assignFileNumbers), so persisting writes them.
// defaultListing is set on a default-order refresh when a remote structure
// provider answered, so persisting reconciles episodes.unlisted without
// renumbering. Partial episode refetches never carry it.
type episodeStructure struct {
	provider             string
	fileNumbers          bool
	order                episodeOrderSettings
	orderRead            bool
	existingEpisodesOnly bool
	defaultListing       defaultOrderListing
}

func withEpisodeStructure(ctx context.Context, structure episodeStructure) context.Context {
	return context.WithValue(ctx, episodeStructureKey{}, structure)
}

func episodeStructureOf(ctx context.Context) episodeStructure {
	structure, _ := ctx.Value(episodeStructureKey{}).(episodeStructure)
	return structure
}

// structureProvider picks the remote provider that numbers the series: the
// preferred one when it has episodes, else the next remote provider of the
// Episodes chain (episodeChain, its slugs in order) that has any. Only
// providers enabled for the library's episodes are in that chain, so a
// disabled or season-only provider is never a candidate. A candidate that
// failed stops the search: falling past it would renumber the show to
// another order for as long as it is down, so the refresh takes no remote
// structure and the stored episodes stay.
func structureProvider(providers []providerStructure, episodeChain []string, preferred string) *providerStructure {
	structure, _ := searchStructureProvider(providers, episodeChain, preferred)
	return structure
}

// structureFailed reports whether the search for the series' structure
// provider (structureProvider) stopped at a candidate that failed, rather
// than finding none that knows the series.
func (s *providerStructures) structureFailed(preferred string) bool {
	_, failed := searchStructureProvider(s.list, s.episodeChain, preferred)
	return failed
}

// searchStructureProvider is structureProvider's search. It also reports
// whether the search stopped at a candidate that failed.
func searchStructureProvider(providers []providerStructure, episodeChain []string, preferred string) (*providerStructure, bool) {
	return searchRemoteStructureProvider(providers, episodeChain, preferred, func(p *providerStructure) bool {
		return len(p.episodes) > 0
	})
}

// searchSeasonStructureProvider picks the first non-failed remote provider of
// seasonChain (preferring preferred) that returned any seasons, stopping at a
// failed candidate.
func searchSeasonStructureProvider(providers []providerStructure, seasonChain []string, preferred string) (*providerStructure, bool) {
	return searchRemoteStructureProvider(providers, seasonChain, preferred, func(p *providerStructure) bool {
		return len(p.seasons) > 0
	})
}

func searchRemoteStructureProvider(providers []providerStructure, chain []string, preferred string, hasData func(*providerStructure) bool) (*providerStructure, bool) {
	remote := func(slug string) *providerStructure {
		for i := range providers {
			if !providers[i].local && providers[i].slug == slug {
				return &providers[i]
			}
		}
		return nil
	}
	candidates := make([]*providerStructure, 0, len(chain))
	if preferred != "" && slices.Contains(chain, preferred) {
		if p := remote(preferred); p != nil {
			candidates = append(candidates, p)
		}
	}
	for _, slug := range chain {
		if p := remote(slug); p != nil && slug != preferred {
			candidates = append(candidates, p)
		}
	}
	for _, candidate := range candidates {
		if candidate.failed {
			return nil, true
		}
		if hasData(candidate) {
			return candidate, false
		}
	}
	return nil, false
}

// bridgeEpisodes finds which structure episode each of another provider's
// episodes is, keyed by index into other. Providers rarely send each other's
// episode IDs, so it works in passes, each over what is still unmatched:
//
//  1. a shared provider ID;
//  2. an air date on which both providers list the same number of episodes,
//     each a consecutive run within one season, paired in episode order
//     (one each is the plain case; two each is a double bill);
//  3. the same numbers on the same date;
//  4. a gap between two matched neighbors: when the other provider has as
//     many unmatched regular episodes between them as the structure provider
//     has between the episodes they matched, pair those in order. This
//     catches air dates that differ by a day across time zones;
//  5. the same default-order numbers on air dates a day apart, within a
//     regular season both providers list with the same episode numbers, each
//     once, and no other match numbers apart. Time zones can put every date
//     of a series a day off, as TMDB and TVDB do for Apple TV+ shows, which
//     leaves pass 4 no neighbor to start from.
//
// Anything else stays unmatched: a wrong match would put one episode's data,
// and later its watch history, on another.
func bridgeEpisodes(structure []*EpisodeResult, other []EpisodeResult) map[int]*EpisodeResult {
	matched := make(map[int]*EpisodeResult)
	taken := make(map[*EpisodeResult]bool)
	pair := func(i int, target *EpisodeResult) {
		matched[i] = target
		taken[target] = true
	}

	byID := make(map[string]*EpisodeResult)
	for _, episode := range structure {
		for key, value := range episode.ProviderIDs {
			if value != "" {
				byID[key+"\x00"+value] = episode
			}
		}
	}
	for i, episode := range other {
		for key, value := range episode.ProviderIDs {
			if target := byID[key+"\x00"+value]; value != "" && target != nil && !taken[target] {
				pair(i, target)
				break
			}
		}
	}

	structureByDate := make(map[string][]*EpisodeResult)
	for _, episode := range structure {
		if date := episodeAirDate(episode.AirDate); date != "" && !taken[episode] {
			structureByDate[date] = append(structureByDate[date], episode)
		}
	}
	otherByDate := make(map[string][]int)
	for i, episode := range other {
		if _, done := matched[i]; done {
			continue
		}
		if date := episodeAirDate(episode.AirDate); date != "" {
			otherByDate[date] = append(otherByDate[date], i)
		}
	}
	for date, indexes := range otherByDate {
		targets := structureByDate[date]
		if len(targets) != len(indexes) {
			continue
		}
		sort.SliceStable(indexes, func(a, b int) bool { return episodeBefore(&other[indexes[a]], &other[indexes[b]]) })
		otherRun := make([]*EpisodeResult, len(indexes))
		for k, i := range indexes {
			otherRun[k] = &other[i]
		}
		if !consecutiveRun(otherRun) || !consecutiveRun(targets) {
			continue
		}
		for k, i := range indexes {
			pair(i, targets[k])
		}
	}

	byNumbers := make(map[episodeResultKey]*EpisodeResult, len(structure))
	for _, episode := range structure {
		byNumbers[episodeResultKey{seasonNumber: episode.SeasonNumber, episodeNumber: episode.EpisodeNumber}] = episode
	}
	pairSameNumbers(byNumbers, other, matched, taken, pair, func(episode, target *EpisodeResult) bool {
		date := episodeAirDate(episode.AirDate)
		return date != "" && episodeAirDate(target.AirDate) == date
	})

	bridgeGaps(structure, other, matched, taken, pair)
	bridgeDayApart(structure, other, matched, taken, pair)
	return matched
}

// pairSameNumbers pairs each unmatched other episode with the free structure
// episode of the same numbers when accept allows it (passes 3 and 5).
func pairSameNumbers(byNumbers map[episodeResultKey]*EpisodeResult, other []EpisodeResult, matched map[int]*EpisodeResult,
	taken map[*EpisodeResult]bool, pair func(int, *EpisodeResult), accept func(episode, target *EpisodeResult) bool) {
	for i := range other {
		if _, done := matched[i]; done {
			continue
		}
		episode := &other[i]
		target := byNumbers[episodeResultKey{seasonNumber: episode.SeasonNumber, episodeNumber: episode.EpisodeNumber}]
		if target != nil && !taken[target] && accept(episode, target) {
			pair(i, target)
		}
	}
}

// bridgeDayApart is pass 5 of bridgeEpisodes. It runs last, so a stronger
// match always wins. The other provider numbers its episodes in its default
// order, so a structure episode is looked up by its default-order place: in
// a DVD order, the same numbers can name another episode. It pairs only in
// regular seasons where both providers list the same episode numbers, each
// once, and no match pairs different numbers in either season: a provider
// that splits or merges an episode numbers the rest of that season apart,
// and providers number specials independently.
func bridgeDayApart(structure []*EpisodeResult, other []EpisodeResult,
	matched map[int]*EpisodeResult, taken map[*EpisodeResult]bool, pair func(int, *EpisodeResult)) {
	byPlace := make(map[episodeResultKey]*EpisodeResult, len(structure))
	listed := make(map[episodeResultKey][2]int) // times structure and other list each place
	for _, episode := range structure {
		season, number := defaultPlace(*episode)
		key := episodeResultKey{seasonNumber: season, episodeNumber: number}
		byPlace[key] = episode
		n := listed[key]
		n[0]++
		listed[key] = n
	}
	for _, episode := range other {
		key := episodeResultKey{seasonNumber: episode.SeasonNumber, episodeNumber: episode.EpisodeNumber}
		n := listed[key]
		n[1]++
		listed[key] = n
	}
	numberedApart := make(map[int]bool)
	for key, n := range listed {
		if n != [2]int{1, 1} {
			numberedApart[key.seasonNumber] = true
		}
	}
	for i, target := range matched {
		season, number := defaultPlace(*target)
		if other[i].SeasonNumber != season || other[i].EpisodeNumber != number {
			numberedApart[other[i].SeasonNumber] = true
			numberedApart[season] = true
		}
	}
	pairSameNumbers(byPlace, other, matched, taken, pair, func(episode, target *EpisodeResult) bool {
		season := episode.SeasonNumber
		return season > 0 && !numberedApart[season] && airDatesWithinADay(episode.AirDate, target.AirDate)
	})
}

// bridgeGaps is pass 4 of bridgeEpisodes, over regular episodes only.
func bridgeGaps(structure []*EpisodeResult, other []EpisodeResult, matched map[int]*EpisodeResult,
	taken map[*EpisodeResult]bool, pair func(int, *EpisodeResult)) {
	var regular []*EpisodeResult
	position := make(map[*EpisodeResult]int)
	for _, episode := range structure {
		if episode.SeasonNumber > 0 {
			position[episode] = len(regular)
			regular = append(regular, episode)
		}
	}
	var order []int
	for i := range other {
		if other[i].SeasonNumber > 0 {
			order = append(order, i)
		}
	}
	sort.SliceStable(order, func(a, b int) bool { return episodeBefore(&other[order[a]], &other[order[b]]) })

	// pairRun pairs a run of unmatched other episodes with the structure's
	// episodes regular[from:to] when the counts agree and none of those is
	// matched yet.
	pairRun := func(run []int, from, to int) {
		if len(run) == 0 || to-from != len(run) {
			return
		}
		for _, t := range regular[from:to] {
			if taken[t] {
				return
			}
		}
		for n, j := range run {
			pair(j, regular[from+n])
		}
	}

	first, last := -1, -1 // indexes into order of the first and last anchor
	for k, i := range order {
		target, ok := matched[i]
		if !ok {
			continue
		}
		to, inRegular := position[target]
		if !inRegular {
			continue
		}
		if last >= 0 {
			pairRun(order[last+1:k], position[matched[order[last]]]+1, to)
		} else {
			first = k
		}
		last = k
	}
	if first < 0 {
		return
	}
	// The runs before the first anchor and after the last: new episodes at the
	// end are the common case, a day apart across time zones.
	pairRun(order[:first], 0, position[matched[order[first]]])
	pairRun(order[last+1:], position[matched[order[last]]]+1, len(regular))
}

// consecutiveRun reports whether episodes, in order, are consecutive
// episodes of one season.
func consecutiveRun(episodes []*EpisodeResult) bool {
	for k := 1; k < len(episodes); k++ {
		if episodes[k].SeasonNumber != episodes[0].SeasonNumber ||
			episodes[k].EpisodeNumber != episodes[k-1].EpisodeNumber+1 {
			return false
		}
	}
	return true
}

func episodeBefore(a, b *EpisodeResult) bool {
	if a.SeasonNumber != b.SeasonNumber {
		return a.SeasonNumber < b.SeasonNumber
	}
	return a.EpisodeNumber < b.EpisodeNumber
}

// flattenEpisodePointers lists the accumulated episodes in season and
// episode order, as pointers the bridge can fill in.
func flattenEpisodePointers(accumulator map[episodeResultKey]*EpisodeResult) []*EpisodeResult {
	out := make([]*EpisodeResult, 0, len(accumulator))
	for _, episode := range accumulator {
		out = append(out, episode)
	}
	sort.Slice(out, func(i, j int) bool { return episodeBefore(out[i], out[j]) })
	return out
}

// episodeAirDate is the date part of a provider air date, empty when unknown.
func episodeAirDate(value string) string {
	value = strings.TrimSpace(value)
	if len(value) >= 10 {
		return value[:10]
	}
	return ""
}

// airDatesWithinADay reports whether two air dates are known and at most one
// day apart.
func airDatesWithinADay(a, b string) bool {
	first, err := time.Parse(time.DateOnly, episodeAirDate(a))
	if err != nil {
		return false
	}
	second, err := time.Parse(time.DateOnly, episodeAirDate(b))
	if err != nil {
		return false
	}
	gap := first.Sub(second)
	return gap >= -24*time.Hour && gap <= 24*time.Hour
}

// providerStructures collects providerStructure values in the order providers
// first answer, which is chain order.
type providerStructures struct {
	list  []providerStructure
	index map[string]int
	// seasonChain is the slugs of the Seasons chain, in order.
	seasonChain []string
	// episodeChain is the slugs of the Episodes chain, in order: the
	// providers that may number the series (structureProvider).
	episodeChain []string
}

func newProviderStructures() *providerStructures {
	return &providerStructures{index: make(map[string]int)}
}

func (s *providerStructures) of(slug string, local bool) *providerStructure {
	if i, ok := s.index[slug]; ok {
		return &s.list[i]
	}
	s.index[slug] = len(s.list)
	s.list = append(s.list, providerStructure{slug: slug, local: local})
	return &s.list[len(s.list)-1]
}

// seasonNumbers lists every season any provider returned, sorted, so each
// provider is asked for the episodes of all of them.
func (s *providerStructures) seasonNumbers() []int {
	seen := make(map[int]bool)
	var out []int
	for _, p := range s.list {
		for _, season := range p.seasons {
			if !seen[season.SeasonNumber] {
				seen[season.SeasonNumber] = true
				out = append(out, season.SeasonNumber)
			}
		}
	}
	sort.Ints(out)
	return out
}

// isEpisodeOrderProvider reports whether slug is a provider whose episode
// order a library or series can follow.
func isEpisodeOrderProvider(slug string) bool {
	return slug == contentid.ProviderTVDB || slug == contentid.ProviderTMDB
}

// firstEpisodeOrderProvider is the first provider of an episode chain whose
// episode order a library can follow, or empty: the order a library without
// its own choice follows.
func firstEpisodeOrderProvider(chain []Provider) string {
	for _, p := range chain {
		if slug := p.Slug(); isEpisodeOrderProvider(slug) {
			return slug
		}
	}
	return ""
}

// firstRemoteEpisodeProvider returns the slug of the first non-local
// EpisodeProvider in chain, or empty.
func firstRemoteEpisodeProvider(chain []Provider) string {
	for _, p := range chain {
		if p == nil {
			continue
		}
		if _, local := p.(IdentityHintProvider); local {
			continue
		}
		if _, ok := p.(EpisodeProvider); ok {
			return p.Slug()
		}
	}
	return ""
}

// seriesDefaultStructureProvider resolves a stable preferred remote structure
// provider for a series without an explicit episode_order_provider: when the
// series belongs to multiple enabled libraries, it uses the combined enabled
// library chain (in library ID order, matching resolveLibrariesChain) so
// alternating per-library and scheduled refreshes choose the same structure
// provider.
func (s *MetadataService) seriesDefaultStructureProvider(ctx context.Context, contentID string, fallbackChain []Provider) (string, error) {
	if s == nil || s.libraryRepo == nil || contentID == "" {
		return firstRemoteEpisodeProvider(fallbackChain), nil
	}
	folderIDs, err := s.libraryRepo.GetFolderIDsForItem(ctx, contentID)
	if err != nil {
		return "", fmt.Errorf("loading libraries for default structure provider: %w", err)
	}
	folderIDs, err = s.enabledChainScopeFolders(ctx, folderIDs)
	if err != nil {
		return "", err
	}
	if len(folderIDs) <= 1 {
		return firstRemoteEpisodeProvider(fallbackChain), nil
	}
	combined, err := s.resolveLibrariesChain(ctx, folderIDs, "episode")
	if err != nil {
		return "", fmt.Errorf("resolving combined episode chain for default structure provider: %w", err)
	}
	if slug := firstRemoteEpisodeProvider(combined); slug != "" {
		return slug, nil
	}
	return firstRemoteEpisodeProvider(fallbackChain), nil
}

// uniqueEpisodeSeasonNumbers lists the distinct valid season numbers present in
// episodes, sorted ascending.
func uniqueEpisodeSeasonNumbers(episodes []EpisodeResult) []int32 {
	seen := make(map[int]bool)
	var out []int32
	for _, ep := range episodes {
		if !seen[ep.SeasonNumber] && catalog.FitsPostgresInteger(ep.SeasonNumber) {
			seen[ep.SeasonNumber] = true
			out = append(out, int32(ep.SeasonNumber)) //nolint:gosec // FitsPostgresInteger checked the range
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// seriesEpisodeOrderProvider returns the provider whose episode order a
// series follows: the setting of the first of its enabled libraries, in
// library order, that picks one. Every library holding the series shares its
// episode rows, so the answer must not depend on which library asked for the
// refresh. Empty means chain order.
func (s *MetadataService) seriesEpisodeOrderProvider(ctx context.Context, contentID string) (string, error) {
	if s == nil || s.libraryRepo == nil || s.folderRepo == nil || contentID == "" {
		return "", nil
	}
	folderIDs, err := s.libraryRepo.GetFolderIDsForItem(ctx, contentID)
	if err != nil {
		return "", fmt.Errorf("loading libraries for the episode order: %w", err)
	}
	if len(folderIDs) == 0 {
		return "", nil
	}
	folders, err := s.folderRepo.ListByIDs(ctx, folderIDs)
	if err != nil {
		return "", fmt.Errorf("loading libraries for the episode order: %w", err)
	}
	sort.SliceStable(folders, func(i, j int) bool {
		if folders[i].SortOrder != folders[j].SortOrder {
			return folders[i].SortOrder < folders[j].SortOrder
		}
		return folders[i].ID < folders[j].ID
	})
	for _, folder := range folders {
		if folder != nil && folder.Enabled && folder.EpisodeOrderProvider != "" {
			return folder.EpisodeOrderProvider, nil
		}
	}
	return "", nil
}
