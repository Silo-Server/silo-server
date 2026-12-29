package metadata

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A season or episode held by several libraries has one poster or still, like
// an item's slots, and takes it from the same selector (selectLocalArtwork).
// The child write runs the selector for each stored child the series' libraries
// share (childArtworkPlan), keeps the child's art where the selector keeps it,
// and stores what it read only after the child rows and their jobs were written.
//
// Only a canonical write selects a child's art. A write in another language may
// replace a provider's image on a row whose text is in that language, but never
// local or uploaded art. A localized season row takes no local art either
// (splitProviderImagePath routes a local source into the source column, which
// the localization row never reads), so such a write has nothing to select.

// ---- Carrying a library's fresh child views to the write

type childArtworkViewsKey struct{}

// childArtworkFresh is what a library's walks saw per child: a season's poster
// view by season number, an episode's still view by season and episode number.
type childArtworkFresh struct {
	seasons  map[int]LocalArtworkView
	episodes map[episodeResultKey]LocalArtworkView
}

// childArtworkViews collects the child discovery of one write. Discovery adds
// the request it just searched; the views are read only when a write needs
// them, so a series held by one library costs no second walk.
type childArtworkViews struct {
	folderID int

	mu      sync.Mutex
	seen    map[string]struct{}
	pending []func(*childArtworkFresh)
	fresh   childArtworkFresh
}

// withChildArtworkViews marks ctx with an empty collection for folderID's child
// discovery. A ctx that already has one for the library keeps it.
func withChildArtworkViews(ctx context.Context, folderID int) context.Context {
	if folderID <= 0 {
		return ctx
	}
	if existing := childArtworkViewsOf(ctx); existing != nil && existing.folderID == folderID {
		return ctx
	}
	return context.WithValue(ctx, childArtworkViewsKey{}, &childArtworkViews{
		folderID: folderID,
		seen:     make(map[string]struct{}),
		fresh: childArtworkFresh{
			seasons:  make(map[int]LocalArtworkView),
			episodes: make(map[episodeResultKey]LocalArtworkView),
		},
	})
}

func childArtworkViewsOf(ctx context.Context) *childArtworkViews {
	views, _ := ctx.Value(childArtworkViewsKey{}).(*childArtworkViews)
	return views
}

// addSeasons records the season walk of req. A nil collection records nothing.
func (c *childArtworkViews) addSeasons(ctx context.Context, source localSidecarSource, req SeasonsRequest) {
	if c == nil || len(req.SeasonDirectoryPaths) == 0 {
		return
	}
	numbers := make([]int, 0, len(req.SeasonDirectoryPaths))
	for number := range req.SeasonDirectoryPaths {
		numbers = append(numbers, number)
	}
	sort.Ints(numbers)
	c.add("s|"+source.Slug()+"|"+joinNumbers(numbers), func(fresh *childArtworkFresh) {
		for number, view := range source.SeasonArtworkViews(ctx, req) {
			if _, ok := fresh.seasons[number]; !ok {
				fresh.seasons[number] = view
			}
		}
	})
}

// addEpisodes records the episode walk of req. A nil collection records nothing.
func (c *childArtworkViews) addEpisodes(ctx context.Context, source localSidecarSource, req EpisodesRequest) {
	if c == nil || len(req.EpisodeFilePaths) == 0 {
		return
	}
	numbers := make([]int, 0, len(req.EpisodeFilePaths))
	for number := range req.EpisodeFilePaths {
		numbers = append(numbers, number)
	}
	sort.Ints(numbers)
	c.add("e|"+source.Slug()+"|"+strconv.Itoa(req.SeasonNumber)+"|"+joinNumbers(numbers), func(fresh *childArtworkFresh) {
		for number, view := range source.EpisodeArtworkViews(ctx, req) {
			key := episodeResultKey{seasonNumber: req.SeasonNumber, episodeNumber: number}
			if _, ok := fresh.episodes[key]; !ok {
				fresh.episodes[key] = view
			}
		}
	})
}

func (c *childArtworkViews) add(key string, read func(*childArtworkFresh)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.seen[key]; ok {
		return
	}
	c.seen[key] = struct{}{}
	c.pending = append(c.pending, read)
}

// read runs the walks added since the last read and returns every view read.
func (c *childArtworkViews) read() childArtworkFresh {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, read := range c.pending {
		read(&c.fresh)
	}
	c.pending = nil
	return c.fresh
}

func joinNumbers(numbers []int) string {
	parts := make([]string, len(numbers))
	for i, n := range numbers {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ",")
}

// ---- One write's run of the selector over the children

// childArtworkFolder is what the plan needs to know of one library holding a
// child.
type childArtworkFolder struct {
	// conflicts is set when the library's series files name another show
	// (conflictingArtworkLibraries): its children's art takes no part.
	conflicts bool
	roots     []string
	// takesLocal says, per child level ("season", "episode"), whether the
	// library's provider chain reads local metadata there.
	takesLocal map[string]bool
}

// childDecision is what one child's run of the selector read, kept for the
// commit.
type childDecision struct {
	key           childArtworkKey
	members       []int
	scopeEligible bool
	fresh         LocalArtworkView
}

// childArtworkPlan holds the selector's inputs for one write of a series'
// seasons and episodes, taken under the series' lock, and what the write stores
// once its rows and jobs are written.
type childArtworkPlan struct {
	s        *MetadataService
	scope    int
	seriesID string
	release  func()

	state   map[childArtworkKey][]int
	stored  map[childArtworkKey]map[int]LocalArtworkView
	folders map[int]childArtworkFolder
	fresh   childArtworkFresh

	decided map[string]*childDecision
	written map[string]bool
}

// beginChildArtwork takes the series' lock and reads the libraries and stored
// observations of the children a canonical write may select art for. It
// returns a nil plan when the write needs none: the series holds no child that
// two libraries share and has no stored observation, or no library's walk was
// carried. A held fence of the caller is reused; otherwise the lock is taken
// once, with the bounded wait. It returns errLocalSidecarBusy when the lock
// cannot be had or the state cannot be read, so nothing the write stores or its
// caller records advances and the next check retries.
func (s *MetadataService) beginChildArtwork(ctx context.Context, seriesID string, canonical bool) (*childArtworkPlan, error) {
	views := childArtworkViewsOf(ctx)
	if !canonical || views == nil || s == nil || s.localSidecars == nil || !s.localArtworkUsable() {
		return nil, nil
	}
	state, err := s.localSidecars.ChildArtworkState(ctx, seriesID)
	if err != nil {
		return nil, localSidecarFaultOf("reading the children's libraries", err)
	}
	if len(state) == 0 {
		return nil, nil
	}
	plan := &childArtworkPlan{
		s: s, scope: views.folderID, seriesID: seriesID,
		decided: make(map[string]*childDecision), written: make(map[string]bool),
	}
	if err := plan.lock(ctx); err != nil {
		return nil, err
	}
	if err := plan.load(ctx); err != nil {
		plan.close()
		return nil, localSidecarFaultOf("reading the children's artwork state", err)
	}
	if len(plan.state) == 0 {
		plan.close()
		return nil, nil
	}
	return plan, nil
}

// lock reuses the caller's fence of the series, or takes the series' lock with
// the bounded wait. A caller that holds another title's lock gets one try
// instead: a process can have a single lock slot (localSidecarLockSlots), so a
// wait could wait on the caller itself, as artworkFence avoids after its first
// lock.
func (p *childArtworkPlan) lock(ctx context.Context) error {
	if artworkFenceHeld(ctx, p.seriesID) {
		fireArtworkFenceHook("held", p.seriesID)
		return nil
	}
	lock := p.s.localSidecars.LockItem
	if heldArtworkFenceID(ctx) != "" {
		lock = p.s.localSidecars.TryLockItem
	}
	unlock, locked, err := lock(ctx, p.seriesID)
	if err != nil {
		return localSidecarFaultOf("taking the series' lock", err)
	}
	if !locked {
		return errLocalSidecarBusy
	}
	p.release = unlock
	fireArtworkFenceHook("acquired", p.seriesID)
	return nil
}

// load reads, under the lock, what the selector needs.
func (p *childArtworkPlan) load(ctx context.Context) error {
	var err error
	if p.state, err = p.s.localSidecars.ChildArtworkState(ctx, p.seriesID); err != nil {
		return err
	}
	if len(p.state) == 0 {
		return nil
	}
	if p.stored, err = p.s.localSidecars.ChildArtworkObservations(ctx, p.seriesID); err != nil {
		return err
	}
	p.folders = make(map[int]childArtworkFolder)
	for _, members := range p.state {
		for _, folderID := range members {
			if _, ok := p.folders[folderID]; ok {
				continue
			}
			folder := childArtworkFolder{takesLocal: make(map[string]bool, 2)}
			for _, level := range []string{ImageCacheTargetSeason, ImageCacheTargetEpisode} {
				sources, err := p.s.localSidecarProviders(ctx, folderID, level)
				if err != nil {
					return err
				}
				folder.takesLocal[level] = len(sources) > 0
			}
			if p.s.folderRepo != nil {
				row, err := p.s.folderRepo.GetByID(ctx, folderID)
				if err != nil {
					return fmt.Errorf("loading library %d: %w", folderID, err)
				}
				folder.roots = row.Paths
			}
			p.folders[folderID] = folder
		}
	}
	series, err := p.s.itemRepo.GetByID(ctx, p.seriesID)
	if err != nil {
		return fmt.Errorf("loading series %s: %w", p.seriesID, err)
	}
	conflicting, err := p.s.conflictingArtworkLibraries(ctx, series, slices.Sorted(maps.Keys(p.folders)))
	if err != nil {
		return err
	}
	for folderID := range conflicting {
		folder := p.folders[folderID]
		folder.conflicts = true
		p.folders[folderID] = folder
	}
	return nil
}

// readViews reads the views of the walks this write carried, unless the
// structure provider numbered the episodes: then the files' numbers do not
// describe the rows and no view is read. It runs under the series' lock, so
// the write that stores last read the files last, and a share that stalls
// holds up the series' other writes until their wait ends. It runs before the
// episode order writes lock is taken, so such a share holds up no order save;
// the caller then asks dropViewsOfExplicitOrder under that lock.
func (p *childArtworkPlan) readViews(ctx context.Context) {
	if p == nil || episodeStructureOf(ctx).provider != "" {
		return
	}
	if views := childArtworkViewsOf(ctx); views != nil {
		p.fresh = views.read()
	}
}

// dropViewsOfExplicitOrder discards the views readViews read when the series
// has an explicit episode order. Such a series carries numbers the files do
// not, so a view read by file number does not describe the row at that number:
// its children read as not covered, and the stored art stays. A full refresh
// knows it (the structure provider numbered the episodes, or the order it
// fetched is current); a scan's re-apply or a reconcile asks the series, and
// the caller holds the episode order writes lock, so a save cannot change the
// answer before the children are written. It asks after the files were read,
// so a save that landed during the walk is seen.
func (p *childArtworkPlan) dropViewsOfExplicitOrder(ctx context.Context) error {
	if p == nil || episodeStructureOf(ctx).provider != "" || episodeStructureOf(ctx).orderRead {
		return nil
	}
	explicit, err := p.s.seriesShowsOtherNumbering(ctx, p.seriesID, p.scope)
	if err != nil {
		return localSidecarFaultOf("reading the series' episode order", err)
	}
	if explicit {
		p.fresh = childArtworkFresh{}
	}
	return nil
}

// close releases the lock the plan took, if any. It is safe to call on a nil
// plan and again.
func (p *childArtworkPlan) close() {
	if p == nil || p.release == nil {
		return
	}
	release := p.release
	p.release = nil
	release()
	fireArtworkFenceHook("released", p.seriesID)
}

// decide runs the selector for one slot of a stored child that two libraries
// share (or hold an observation of), and remembers what the commit needs.
func (p *childArtworkPlan) decide(key childArtworkKey, level string, slot ArtworkSlot, current string, locked, provider bool, fresh LocalArtworkView) slotAction {
	decision := p.decided[key.contentID]
	if decision == nil {
		decision = &childDecision{key: key, members: p.state[key], fresh: fresh}
		p.decided[key.contentID] = decision
	}
	var members []selectionMember
	for _, folderID := range p.state[key] {
		folder := p.folders[folderID]
		scoped := folderID == p.scope && fresh != nil
		// A library's recorded identity can predate this write: the write
		// that carries the library's fresh view checked its files itself,
		// and a library whose files name another title carries none. Only a
		// slot it read cleanly counts, though: elsewhere its stored view, from
		// the files that conflicted, would stand in.
		readCleanly := scoped && fresh[slot].Known
		if (folder.conflicts && !readCleanly) || !folder.takesLocal[level] {
			continue
		}
		if scoped {
			decision.scopeEligible = true
		}
		members = append(members, selectionMember{
			folderID: folderID,
			roots:    folder.roots,
			view:     mergeObservedView(fresh, scoped, p.stored[key][folderID]),
			listed:   listedSources(p.stored[key][folderID]),
		})
	}
	return selectSlot(members, selectionSlot{slot: slot, current: strings.TrimSpace(current), locked: locked, provider: provider})
}

// season applies the selector to the poster of a stored season and rewrites
// result, the season the write received, so the write that follows takes the
// winner, the provider poster, or nothing in place of this library's own local
// poster. It reports true for keep when the stored poster stays whatever the
// write computes: the caller then restores the row's poster columns. It reports
// true for planned when the selector decided the poster: the caller then takes
// the provider's choice as it stands and probes no folder to retain a source
// the selector let go of.
func (p *childArtworkPlan) season(existing *models.Season, result *SeasonResult, locked bool) (keep, planned bool) {
	if p == nil || existing == nil {
		return false, false
	}
	key := childArtworkKey{targetType: RefreshTargetSeason, contentID: existing.ContentID}
	if _, ok := p.state[key]; !ok {
		return false, false
	}
	remote, remoteThumbhash := result.remotePosterPath, result.remotePosterThumbhash
	if remote == "" && !isLocalImageSourcePath(result.PosterPath) {
		remote, remoteThumbhash = result.PosterPath, result.PosterThumbhash
	}
	action := p.decide(key, ImageCacheTargetSeason, ArtworkSlotPoster, existing.PosterSourcePath, locked, remote != "", p.fresh.seasons[existing.SeasonNumber])
	if action.kind == actionApply {
		// The winner takes the library's own local image's place; the remote
		// image it displaces stays as the stand-in until the copy is cached.
		result.remotePosterPath, result.remotePosterThumbhash = remote, remoteThumbhash
		result.PosterPath, result.PosterThumbhash = action.winner.Source, ""
		return false, true
	}
	// Otherwise this library's own local image never applies on its own: the
	// provider's image decides, or the stored one stays.
	result.remotePosterPath, result.remotePosterThumbhash = "", ""
	result.PosterPath, result.PosterThumbhash = remote, remoteThumbhash
	return action.kind == actionKeep, true
}

// episode is season for an episode's still.
func (p *childArtworkPlan) episode(existing *models.Episode, result *EpisodeResult, locked bool) (keep, planned bool) {
	if p == nil || existing == nil {
		return false, false
	}
	key := childArtworkKey{targetType: RefreshTargetEpisode, contentID: existing.ContentID}
	if _, ok := p.state[key]; !ok {
		return false, false
	}
	remote, remoteThumbhash := result.stillFallback, ""
	if remote == "" && !isLocalImageSourcePath(result.StillPath) {
		remote, remoteThumbhash = result.StillPath, result.StillThumbhash
	}
	fresh := p.fresh.episodes[episodeResultKey{seasonNumber: existing.SeasonNumber, episodeNumber: existing.EpisodeNumber}]
	action := p.decide(key, ImageCacheTargetEpisode, ArtworkSlotStill, existing.StillSourcePath, locked, remote != "", fresh)
	if action.kind == actionApply {
		result.stillFallback = remote
		result.StillPath, result.StillThumbhash = action.winner.Source, ""
		return false, true
	}
	result.stillFallback = ""
	result.StillPath, result.StillThumbhash = remote, remoteThumbhash
	return action.kind == actionKeep, true
}

// wrote marks a child's row as written, so the commit stores its observation.
func (p *childArtworkPlan) wrote(contentID string) {
	if p != nil {
		p.written[contentID] = true
	}
}

// unwritten returns the content IDs of the children the selector decided whose
// rows the write did not store, in order: a row that failed to write, which the
// write's caller must not treat as applied.
func (p *childArtworkPlan) unwritten() []string {
	if p == nil {
		return nil
	}
	var ids []string
	for id := range p.decided {
		if !p.written[id] {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// commit stores the observations of the children this write decided and
// wrote, in one transaction, after their rows and jobs were stored. A child
// the write did not cover keeps its stored observation.
func (p *childArtworkPlan) commit(ctx context.Context) error {
	if p == nil {
		return nil
	}
	commits := make([]artworkCommit, 0, len(p.decided))
	for id, decision := range p.decided {
		if !p.written[id] {
			continue
		}
		commit := artworkCommit{
			ContentID: id, TargetType: decision.key.targetType, ItemID: p.seriesID,
			Folder: p.scope, Members: decision.members, DeleteAll: len(decision.members) <= 1,
		}
		if decision.scopeEligible && !commit.DeleteAll {
			commit.Slots = decision.fresh
		}
		commits = append(commits, commit)
	}
	slices.SortFunc(commits, func(a, b artworkCommit) int { return strings.Compare(a.ContentID, b.ContentID) })
	for _, commit := range commits {
		if err := fireArtworkCommitHook(commit.TargetType); err != nil {
			return err
		}
	}
	return p.s.localSidecars.CommitArtworkObservationBatch(ctx, commits)
}

// ---- Artwork-only writes

type artworkOnlyKey struct{}

// withArtworkOnly marks a child re-apply as a reconcile: it writes the art the
// libraries now offer and leaves every other value as stored.
func withArtworkOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, artworkOnlyKey{}, true)
}

func artworkOnlyOf(ctx context.Context) bool {
	only, _ := ctx.Value(artworkOnlyKey{}).(bool)
	return only
}

// withUnansweredChildren adds an artwork-only result for each changed season
// and episode the local files gave no result for, when the series has a child
// two libraries share. The files that changed supply nothing for such a child
// now (its only art or NFO was removed), and the other library's art may now
// win: the write runs the selector for it with the view this library read,
// which holds no candidate, and changes no other column but updated_at. A child no library
// shares is skipped by the write, so its stored values stay in place.
func (s *MetadataService) withUnansweredChildren(
	ctx context.Context,
	seriesID string,
	seasons []SeasonResult,
	episodes []EpisodeResult,
	changedSeasons []int,
	changedEpisodes []episodeResultKey,
) ([]SeasonResult, []EpisodeResult, error) {
	var seasonNumbers []int
	for _, number := range changedSeasons {
		if !slices.ContainsFunc(seasons, func(r SeasonResult) bool { return r.SeasonNumber == number }) {
			seasonNumbers = append(seasonNumbers, number)
		}
	}
	var episodeKeys []episodeResultKey
	for _, key := range changedEpisodes {
		if !slices.ContainsFunc(episodes, func(r EpisodeResult) bool {
			return r.SeasonNumber == key.seasonNumber && r.EpisodeNumber == key.episodeNumber
		}) {
			episodeKeys = append(episodeKeys, key)
		}
	}
	if len(seasonNumbers) == 0 && len(episodeKeys) == 0 {
		return seasons, episodes, nil
	}
	if childArtworkViewsOf(ctx) == nil || s == nil || s.localSidecars == nil || !s.localArtworkUsable() {
		return seasons, episodes, nil
	}
	state, err := s.localSidecars.ChildArtworkState(ctx, seriesID)
	if err != nil {
		return nil, nil, localSidecarFaultOf("reading the children's libraries", err)
	}
	if len(state) == 0 {
		return seasons, episodes, nil
	}
	return append(seasons, artworkOnlySeasons(seasonNumbers, nil)...), append(episodes, artworkOnlyEpisodes(episodeKeys, nil)...), nil
}

// artworkOnlySeasons returns, for each season number asked about, a result that
// carries only the poster this library found: the stored text merges as it was.
func artworkOnlySeasons(numbers []int, found map[int]*SeasonResult) []SeasonResult {
	out := make([]SeasonResult, 0, len(numbers))
	for _, number := range numbers {
		result := SeasonResult{SeasonNumber: number, artworkOnly: true}
		if season := found[number]; season != nil {
			result.PosterPath, result.PosterThumbhash = season.PosterPath, season.PosterThumbhash
		}
		out = append(out, result)
	}
	return out
}

// artworkOnlyEpisodes is artworkOnlySeasons for episodes' stills.
func artworkOnlyEpisodes(keys []episodeResultKey, found map[episodeResultKey]*EpisodeResult) []EpisodeResult {
	out := make([]EpisodeResult, 0, len(keys))
	for _, key := range keys {
		result := EpisodeResult{SeasonNumber: key.seasonNumber, EpisodeNumber: key.episodeNumber, artworkOnly: true}
		if episode := found[key]; episode != nil {
			result.StillPath, result.StillThumbhash = episode.StillPath, episode.StillThumbhash
		}
		out = append(out, result)
	}
	return out
}
