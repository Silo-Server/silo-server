package metadata

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/models"
)

// A title held by several libraries has one artwork slot per kind, but each
// library offers its own local candidates. Writing the slot from whichever
// library happens to run makes the result depend on scan order, and a library
// that cannot see another's files would replace or clear its art.
//
// So each library records what it saw (an observation, see
// local_artwork_observation_repo.go), and selectLocalArtwork folds the views of
// every member library into one action per slot. It is pure: the caller reads
// the members, views and stored art, and applies the actions. The fence and
// the plan below are that caller's side for an item write.

// slotActionKind says what a write does to one artwork slot.
type slotActionKind int

const (
	// actionKeep leaves the slot as stored.
	actionKeep slotActionKind = iota
	// actionApply sets the slot to the winning candidate.
	actionApply
	// actionRemove clears the slot.
	actionRemove
	// actionFallback leaves the slot to the provider choice the write makes
	// without local candidates.
	actionFallback
)

// slotAction is the selector's answer for one slot.
type slotAction struct {
	slot ArtworkSlot
	kind slotActionKind
	// Apply only: the winning candidate and the library that offered it. For
	// the backdrop slot list is that library's ordered backdrops, the winner
	// first; for every other slot it holds the winner alone.
	winner   LocalArtworkCandidate
	folderID int
	list     []LocalArtworkCandidate
}

// selectionMember is a library that holds the target and takes local metadata
// at its level.
type selectionMember struct {
	folderID int
	// roots are the library's root folders, which name the owner of a
	// file:// source no observation lists.
	roots []string
	// view is what the library offers per slot: this call's fresh view where
	// it read the slot cleanly, else the stored observation, else nothing (a
	// slot absent from the view is unknown).
	view LocalArtworkView
	// listed holds the sources the library's stored observation lists per slot.
	listed map[ArtworkSlot][]string
}

// selectionSlot is one slot of the target as stored.
type selectionSlot struct {
	slot ArtworkSlot
	// current is the slot's stored source, "" when empty.
	current string
	locked  bool
	// provider is set when a provider image or a replacement still pending for
	// the slot exists.
	provider bool
}

type selectionInput struct {
	members []selectionMember
	slots   []selectionSlot
}

// isPrimaryArtworkSlot reports the slots that keep their art when no library
// offers any: the poster, the backdrop and an episode's still, the only art a
// season or episode holds. The rest clear when the libraries that hold them all
// report them gone.
func isPrimaryArtworkSlot(slot ArtworkSlot) bool {
	return slot == ArtworkSlotPoster || slot == ArtworkSlotBackdrop || slot == ArtworkSlotStill
}

// selectLocalArtwork decides each slot in turn:
//
//  1. a locked slot is kept;
//  2. a slot whose current source belongs to a member that has no view of it is
//     kept, because that member may still offer it;
//  3. otherwise the best candidate across the known views wins, by name tier,
//     then origin path bytes, then source, so the order libraries are written
//     in never matters;
//  4. with no candidate, a provider image decides (fallback), else the poster
//     and backdrop keep their art and any other slot clears, but only when it
//     holds a local source: art that is not a local sidecar was never this
//     selector's to remove.
func selectLocalArtwork(in selectionInput) []slotAction {
	actions := make([]slotAction, 0, len(in.slots))
	for _, slot := range in.slots {
		actions = append(actions, selectSlot(in.members, slot))
	}
	return actions
}

func selectSlot(members []selectionMember, slot selectionSlot) slotAction {
	if slot.locked {
		return slotAction{slot: slot.slot, kind: actionKeep}
	}
	for _, owner := range slotOwners(members, slot) {
		if !owner.view[slot.slot].Known {
			return slotAction{slot: slot.slot, kind: actionKeep}
		}
	}
	var winner *selectionMember
	for i := range members {
		view := members[i].view[slot.slot]
		if !view.Known || len(view.Candidates) == 0 {
			continue
		}
		if winner == nil || candidateBefore(view.Candidates[0], members[i].folderID, winner.view[slot.slot].Candidates[0], winner.folderID) {
			winner = &members[i]
		}
	}
	switch {
	case winner != nil:
		list := slices.Clone(winner.view[slot.slot].Candidates)
		if slot.slot != ArtworkSlotBackdrop {
			list = list[:1]
		}
		return slotAction{slot: slot.slot, kind: actionApply, winner: list[0], folderID: winner.folderID, list: list}
	case slot.provider:
		return slotAction{slot: slot.slot, kind: actionFallback}
	case isPrimaryArtworkSlot(slot.slot) || !isLocalImageSourcePath(slot.current):
		return slotAction{slot: slot.slot, kind: actionKeep}
	default:
		return slotAction{slot: slot.slot, kind: actionRemove}
	}
}

// candidateBefore orders candidates by tier, origin path bytes, source, and the
// offering library as the last resort, so two libraries that report the same
// file still agree.
func candidateBefore(a LocalArtworkCandidate, aFolder int, b LocalArtworkCandidate, bFolder int) bool {
	return cmp.Or(
		cmp.Compare(a.Tier, b.Tier),
		strings.Compare(a.Origin, b.Origin),
		strings.Compare(a.Source, b.Source),
		cmp.Compare(aFolder, bFolder),
	) < 0
}

// slotOwners returns the members that own the slot's current source: those
// whose stored observation lists it; else, for a sidecar file, the member whose
// library root holds the path; else, for an image URL an NFO names that no
// observation lists (art written before observations existed), every member.
func slotOwners(members []selectionMember, slot selectionSlot) []selectionMember {
	if slot.current == "" {
		return nil
	}
	var owners []selectionMember
	for _, member := range members {
		if slices.Contains(member.listed[slot.slot], slot.current) {
			owners = append(owners, member)
		}
	}
	if len(owners) > 0 {
		return owners
	}
	if path, ok := localImageSourceFilePath(slot.current); ok {
		for _, member := range members {
			if slices.ContainsFunc(member.roots, func(root string) bool { return pathUnder(path, root) }) {
				owners = append(owners, member)
			}
		}
		return owners
	}
	if _, ok := localMetadataImageURL(slot.current); ok {
		return members
	}
	return nil
}

// pathUnder reports whether path is root or lies below it.
func pathUnder(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}

// mergeObservedView builds one member's view of a target: the fresh view of the
// library this call read (scoped is true), where it read the slot cleanly, else
// the stored observation, else nothing, which reads as unknown.
func mergeObservedView(fresh LocalArtworkView, scoped bool, stored LocalArtworkView) LocalArtworkView {
	view := make(LocalArtworkView, len(stored))
	for slot, observed := range stored {
		view[slot] = observed
	}
	if scoped {
		for slot, seen := range fresh {
			if seen.Known {
				view[slot] = seen
			}
		}
	}
	return view
}

// listedSources returns the sources an observation lists per slot.
func listedSources(stored LocalArtworkView) map[ArtworkSlot][]string {
	listed := make(map[ArtworkSlot][]string, len(stored))
	for slot, observed := range stored {
		for _, candidate := range observed.Candidates {
			listed[slot] = append(listed[slot], candidate.Source)
		}
	}
	return listed
}

// ---- Carrying a library's fresh view to the write

type localArtworkViewKey struct{}

// localArtworkViewCarrier hands a write the view of the library it was scoped
// to. Discovery builds the carrier with the request it just searched; the view
// is read only when a write needs it, so a title held by one library costs no
// second walk.
type localArtworkViewCarrier struct {
	folderID int
	provider string
	read     func() LocalArtworkView
	once     sync.Once
	view     LocalArtworkView
}

func (c *localArtworkViewCarrier) fresh() LocalArtworkView {
	c.once.Do(func() { c.view = c.read() })
	return c.view
}

// withLocalItemArtworkView marks ctx with the view of folderID's item artwork,
// read by source for req on demand.
func withLocalItemArtworkView(ctx context.Context, folderID int, source localSidecarSource, req ImageRequest) context.Context {
	if folderID <= 0 {
		return ctx
	}
	return context.WithValue(ctx, localArtworkViewKey{}, &localArtworkViewCarrier{
		folderID: folderID,
		provider: source.Slug(),
		read:     func() LocalArtworkView { return source.ItemArtworkView(ctx, req) },
	})
}

func localArtworkViewOf(ctx context.Context) *localArtworkViewCarrier {
	carrier, _ := ctx.Value(localArtworkViewKey{}).(*localArtworkViewCarrier)
	return carrier
}

// ---- The fence

type heldArtworkFenceKey struct{}

// withHeldArtworkFence records that the caller holds contentID's lock, so the
// write it makes reuses the lock as its fence and takes no second slot.
func withHeldArtworkFence(ctx context.Context, contentID string) context.Context {
	return context.WithValue(ctx, heldArtworkFenceKey{}, contentID)
}

func artworkFenceHeld(ctx context.Context, contentID string) bool {
	held := heldArtworkFenceID(ctx)
	return held != "" && held == contentID
}

// heldArtworkFenceID returns the title whose lock the caller holds, "" when
// none.
func heldArtworkFenceID(ctx context.Context) string {
	held, _ := ctx.Value(heldArtworkFenceKey{}).(string)
	return held
}

// testHookLocalArtworkFence is nil in production. A test sets it to run code
// at the fence's events: "acquired" and "released" for a lock the write took,
// "held" for one its caller took.
var testHookLocalArtworkFence func(event, itemID string)

func fireArtworkFenceHook(event, itemID string) {
	if hook := testHookLocalArtworkFence; hook != nil {
		hook(event, itemID)
	}
}

// testHookLocalArtworkCommit is nil in production. A test sets it to fail the
// commit of the observations of a target type ("item", "season" or "episode").
var testHookLocalArtworkCommit func(targetType string) error

func fireArtworkCommitHook(targetType string) error {
	if hook := testHookLocalArtworkCommit; hook != nil {
		return hook(targetType)
	}
	return nil
}

// artworkFence is one write's claim on a title's artwork. A title held by one
// library with no observation needs none, and the write takes today's path.
// Otherwise the write holds the title's lock from the moment it reads the item
// until its artwork jobs are queued and its observations stored, so no other
// write publishes in between from a view this one has replaced.
//
// Lock order: the fence comes before the provider dedup lock, as on the scan
// re-apply path. A write that finds its target ID moved after it took the
// dedup lock cannot wait for another fence (that would reverse the order), so
// it tries once and fails busy when the new title's fence is taken.
type artworkFence struct {
	s       *MetadataService
	scope   int
	carrier *localArtworkViewCarrier
	// eligible is set when the write has the scoped library's view to give.
	eligible bool
	// entered is set by the first enter call, whatever ID it had; only that
	// call may wait for the lock.
	entered bool
	// evaluated is the last ID enter looked at.
	evaluated string
	// id is the title the fence covers, "" when none.
	id         string
	callerHeld bool
	release    func()
}

// newArtworkFence returns the fence of one mergeAndPersist call.
func (s *MetadataService) newArtworkFence(ctx context.Context, req ProcessRequest) *artworkFence {
	f := &artworkFence{s: s}
	carrier := localArtworkViewOf(ctx)
	if s == nil || s.localSidecars == nil || !s.localArtworkUsable() || req.enrichmentOnly || carrier == nil {
		return f
	}
	if scope := parseProcessFolderID(req.FolderID); scope <= 0 || scope != carrier.folderID {
		return f
	}
	f.scope, f.carrier, f.eligible = carrier.folderID, carrier, true
	return f
}

// enter makes the fence cover contentID when the title needs one. The first
// call may wait for the lock (nothing else is held yet, even when it has no
// ID to cover); every later call, after the target ID moved under the dedup
// lock, tries once. It returns errLocalSidecarBusy when the fence cannot be
// had or its state cannot be read, so nothing the write stored or its caller
// recorded advances and the next check retries.
func (f *artworkFence) enter(ctx context.Context, contentID string) error {
	if !f.eligible {
		return nil
	}
	first := !f.entered
	f.entered = true
	if contentID == "" || contentID == f.evaluated {
		return nil
	}
	f.evaluated = contentID
	members, hasObservations, err := f.s.localSidecars.ItemArtworkState(ctx, contentID)
	if err != nil {
		return localSidecarFaultOf("reading the title's libraries", err)
	}
	previousCallers, previousID := f.callerHeld, f.id
	f.close()
	f.id, f.callerHeld = "", false
	if len(members) <= 1 && !hasObservations {
		return nil
	}
	if artworkFenceHeld(ctx, contentID) {
		f.id, f.callerHeld = contentID, true
		fireArtworkFenceHook("held", contentID)
		return nil
	}
	if previousCallers && previousID != "" {
		// The caller's fence covers the old ID. Releasing it is the caller's.
		return errLocalSidecarBusy
	}
	lock := f.s.localSidecars.LockItem
	if !first {
		lock = f.s.localSidecars.TryLockItem
	}
	unlock, locked, err := lock(ctx, contentID)
	if err != nil {
		return localSidecarFaultOf("taking the title's lock", err)
	}
	if !locked {
		return errLocalSidecarBusy
	}
	f.id, f.release = contentID, unlock
	fireArtworkFenceHook("acquired", contentID)
	return nil
}

// close releases the lock the write took, if any. It is safe to call again.
func (f *artworkFence) close() {
	if f == nil || f.release == nil {
		return
	}
	release, id := f.release, f.id
	f.release = nil
	release()
	fireArtworkFenceHook("released", id)
}

// ---- One write's run of the selector

// artworkPlan holds the selector's actions for one write of an item and what
// the write stores once it has succeeded.
type artworkPlan struct {
	scope         int
	itemID        string
	provider      string
	members       []int
	scopeEligible bool
	fresh         LocalArtworkView
	actions       []slotAction
}

// plan runs the selector for the title the fence covers, reading the
// libraries, observations and stored art under the fence. It returns nil when
// the title turns out to need no selection. images are the write's candidates.
func (f *artworkFence) plan(ctx context.Context, existing *models.MediaItem, images []RemoteImage) (*artworkPlan, error) {
	if f.id == "" || existing == nil || existing.ContentID != f.id {
		return nil, nil
	}
	members, hasObservations, err := f.s.localSidecars.ItemArtworkState(ctx, f.id)
	if err != nil {
		return nil, err
	}
	if len(members) <= 1 && !hasObservations {
		return nil, nil
	}
	observed, err := f.s.localSidecars.ArtworkObservations(ctx, RefreshTargetItem, f.id)
	if err != nil {
		return nil, err
	}
	stored := make(map[int]LocalArtworkView, len(observed))
	for _, observation := range observed {
		stored[observation.FolderID] = observation.Slots
	}
	level := providerChainContentLevel(existing.Type)
	plan := &artworkPlan{scope: f.scope, itemID: f.id, provider: f.carrier.provider, members: members}
	// The scoped library's own files agree with the item, or the write would
	// carry no view of them.
	others := slices.DeleteFunc(slices.Clone(members), func(folderID int) bool { return folderID == f.scope })
	conflicting, err := f.s.conflictingArtworkLibraries(ctx, existing, others)
	if err != nil {
		return nil, err
	}
	var eligible []selectionMember
	for _, folderID := range members {
		if conflicting[folderID] {
			continue
		}
		sources, err := f.s.localSidecarProviders(ctx, folderID, level)
		if err != nil {
			return nil, err
		}
		if len(sources) == 0 {
			continue
		}
		var roots []string
		if f.s.folderRepo != nil {
			folder, err := f.s.folderRepo.GetByID(ctx, folderID)
			if err != nil {
				return nil, fmt.Errorf("loading library %d: %w", folderID, err)
			}
			roots = folder.Paths
		}
		scoped := folderID == f.scope
		var fresh LocalArtworkView
		if scoped {
			fresh = f.carrier.fresh()
			plan.scopeEligible, plan.fresh = true, fresh
		}
		eligible = append(eligible, selectionMember{
			folderID: folderID,
			roots:    roots,
			view:     mergeObservedView(fresh, scoped, stored[folderID]),
			listed:   listedSources(stored[folderID]),
		})
	}
	var slots []selectionSlot
	for _, field := range itemArtworkFields(existing) {
		slots = append(slots, selectionSlot{
			slot:     artworkSlotOfImageType(field.imageType),
			current:  strings.TrimSpace(*field.source),
			locked:   artworkSlotLocked(existing, field.imageType),
			provider: hasRemoteImageOfType(images, field.imageType),
		})
	}
	plan.actions = selectLocalArtwork(selectionInput{members: eligible, slots: slots})
	return plan, nil
}

// kind returns the action for slot. A nil plan, the write that ran no
// selector, answers fallback: today's rule.
func (p *artworkPlan) kind(slot ArtworkSlot) slotActionKind {
	if p == nil {
		return actionFallback
	}
	for _, action := range p.actions {
		if action.slot == slot {
			return action.kind
		}
	}
	return actionFallback
}

// images returns the write's candidates with the selector's choice in place of
// this library's own local candidates: the winners lead, in slot order and, for
// backdrops, the winning library's order, then every non-local image.
func (p *artworkPlan) images(images []RemoteImage) []RemoteImage {
	out := make([]RemoteImage, 0, len(images))
	for _, action := range p.actions {
		if action.kind != actionApply {
			continue
		}
		for _, candidate := range action.list {
			out = append(out, RemoteImage{ProviderID: p.provider, URL: candidate.Source, Type: imageTypeOfArtworkSlot(action.slot)})
		}
	}
	for _, image := range images {
		if !isLocalImageSourcePath(image.URL) {
			out = append(out, image)
		}
	}
	return out
}

// keepStored puts the stored art back in every slot the selector keeps, however
// the merge moved it.
func (p *artworkPlan) keepStored(item, existing *models.MediaItem) {
	stored := itemArtworkFields(existing)
	for i, field := range itemArtworkFields(item) {
		if p.kind(artworkSlotOfImageType(field.imageType)) != actionKeep {
			continue
		}
		*field.path, *field.source = *stored[i].path, *stored[i].source
		if field.thumbhash != nil {
			*field.thumbhash = *stored[i].thumbhash
		}
	}
}

// removeSlots clears every slot the selector removes.
func (p *artworkPlan) removeSlots(item *models.MediaItem) {
	for _, field := range itemArtworkFields(item) {
		if p.kind(artworkSlotOfImageType(field.imageType)) != actionRemove {
			continue
		}
		*field.path, *field.source = "", ""
		if field.thumbhash != nil {
			*field.thumbhash = ""
		}
	}
}

// backdropRetention returns retention judged by the selector's backdrop
// choice: the winning library's list is complete, so a stored extra backdrop
// from a local file that list lacks is gone.
func (p *artworkPlan) backdropRetention(retention *localArtworkRetention) *localArtworkRetention {
	other := *retention
	other.searched, other.authoritativeBackdrops = true, true
	return &other
}

// commit stores the scoped library's cleanly read slots, drops the rows of
// libraries that no longer hold the title, and, when at most one library holds
// it, every row of the title. The write calls it only after the item, its
// extras and its jobs were stored.
func (p *artworkPlan) commit(ctx context.Context, s *MetadataService) error {
	if err := fireArtworkCommitHook(RefreshTargetItem); err != nil {
		return err
	}
	commit := artworkCommit{
		ContentID: p.itemID, TargetType: RefreshTargetItem, ItemID: p.itemID,
		Folder: p.scope, Members: p.members, DeleteAll: len(p.members) <= 1,
	}
	if p.scopeEligible && !commit.DeleteAll {
		commit.Slots = p.fresh
	}
	if err := s.localSidecars.CommitArtworkObservations(ctx, commit); err != nil {
		return err
	}
	slog.DebugContext(ctx, "metadata: stored local artwork observations", "component", "metadata",
		"content_id", p.itemID, "folder_id", p.scope, "libraries", len(p.members))
	return nil
}

// A pinned movie rejects even the first ID an NFO declares. Apply that
// rule to both fresh artwork and observations from another library.
func (s *MetadataService) artworkIdentityConflicts(ctx context.Context, declared map[string]string, item *models.MediaItem) (bool, error) {
	if len(declared) > 0 && item.Type == matchContentTypeMovie && contentid.IsLocal(item.ContentID) {
		pinned, _, err := s.pinnedUnmatchedBySplit(ctx, item.ContentID)
		if err != nil || pinned {
			return pinned, err
		}
	}
	return s.seriesLocalIdentityConflicts(ctx, declared, item)
}

// conflictingArtworkLibraries returns the libraries among folders whose files,
// as their last check recorded them, name another title than the one item
// keeps (artworkIdentityConflicts). Their art describes that title, so, as
// their own writes skip local metadata, their observations take no part in the
// selection of the item's or its children's art.
func (s *MetadataService) conflictingArtworkLibraries(ctx context.Context, item *models.MediaItem, folders []int) (map[int]bool, error) {
	conflicting := make(map[int]bool)
	for _, folderID := range folders {
		records, err := s.localSidecars.Get(ctx, folderID, RefreshTargetItem, []string{item.ContentID})
		if err != nil {
			return nil, fmt.Errorf("loading library %d's record of %s: %w", folderID, item.ContentID, err)
		}
		record, ok := records[item.ContentID]
		if !ok {
			continue
		}
		conflicts, err := s.artworkIdentityConflicts(ctx, record.ProviderIDs, item)
		if err != nil {
			return nil, err
		}
		if conflicts {
			conflicting[folderID] = true
		}
	}
	return conflicting, nil
}

// hasRemoteImageOfType reports whether a provider image the write can apply
// exists for the slot. A clear-art image a provider labels a logo (older TVDB
// plugins) is one applyBestImages never takes, so it is no fallback for the
// logo slot.
func hasRemoteImageOfType(images []RemoteImage, imageType ImageType) bool {
	return slices.ContainsFunc(images, func(image RemoteImage) bool {
		return image.Type == imageType && strings.TrimSpace(image.URL) != "" && !isLocalImageSourcePath(image.URL) &&
			isWordmarkLogoCandidate(image)
	})
}

func artworkSlotOfImageType(imageType ImageType) ArtworkSlot {
	switch imageType {
	case ImageBackdrop:
		return ArtworkSlotBackdrop
	case ImageLogo:
		return ArtworkSlotLogo
	case ImageBanner:
		return ArtworkSlotBanner
	case ImageThumb:
		return ArtworkSlotThumb
	case ImageClearArt:
		return ArtworkSlotClearArt
	case ImageDisc:
		return ArtworkSlotDisc
	case ImageStill:
		return ArtworkSlotStill
	default:
		return ArtworkSlotPoster
	}
}

func imageTypeOfArtworkSlot(slot ArtworkSlot) ImageType {
	switch slot {
	case ArtworkSlotBackdrop:
		return ImageBackdrop
	case ArtworkSlotLogo:
		return ImageLogo
	case ArtworkSlotBanner:
		return ImageBanner
	case ArtworkSlotThumb:
		return ImageThumb
	case ArtworkSlotClearArt:
		return ImageClearArt
	case ArtworkSlotDisc:
		return ImageDisc
	case ArtworkSlotStill:
		return ImageStill
	default:
		return ImagePoster
	}
}
