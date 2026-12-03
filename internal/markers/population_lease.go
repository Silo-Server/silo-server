package markers

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// passKind is what asked for a pass.
type passKind int

const (
	// passRead is a playback or catalog read, through Populate. In stored
	// mode it runs only with lazy playback on.
	passRead passKind = iota
	// passRefresh is an explicit refresh, which bypasses cached answers.
	passRefresh
	// passSync is a scheduled sync, which never waits for the file.
	passSync
)

// passInputs are what a pass takes from the settings and the providers
// before it leases the file.
type passInputs struct {
	storage OnlineStorage
	entries []fetchEntry
}

// prepare reads what a pass runs under. ok is false when online lookups are
// off, a read finds stored mode without lazy playback, or no provider is
// enabled, which leaves the file as it is.
func (s *PopulationService) prepare(ctx context.Context, settings populationSettingValues, kind passKind) (passInputs, bool, error) {
	if kind == passRead {
		storage, err := settings.storage()
		if err != nil {
			return passInputs{}, false, err
		}
		if storage == OnlineStorageStored && strings.TrimSpace(settings.lazyPlayback) != settingEnabled {
			return passInputs{}, false, nil
		}
	}
	if !s.enabled(ctx, settings) {
		return passInputs{}, false, nil
	}
	storage, err := settings.storage()
	if err != nil {
		return passInputs{}, false, err
	}
	if s.opts.RefreshProviders != nil {
		if err := s.opts.RefreshProviders(ctx); err != nil {
			return passInputs{}, false, err
		}
	}
	entries := s.opts.Registry.fetchEntries()
	return passInputs{storage: storage, entries: entries}, len(entries) > 0, nil
}

// readAnswer is what a read returns without a pass: the file and the changed
// flag populate reports. done is false when a pass has work to do, and busy
// when another pass holds the file, so leasing it now would fail.
type readAnswer struct {
	file    *models.MediaFile
	changed bool
	done    bool
	busy    bool
}

// claimFile leases the file for a pass that has work to do. Before each
// attempt a read checks whether the file is settled, so a read that finds
// nothing to fetch or write returns at once without the lease, and a read
// waiting behind another pass returns as soon as that pass has stored its
// answers. An explicit refresh, which always fetches, and a sync, whose
// candidates are already due, go straight to the lease. While another pass
// holds the file, a waiting pass checks only the lease. Once the lease is free
// it reads the settings and providers again, and the pass runs under the
// inputs claimFile returns; when they now rule a pass out, it returns the file
// as stored.
func (s *PopulationService) claimFile(ctx context.Context, file *models.MediaFile, in passInputs, kind passKind) (FetchClaim, passInputs, readAnswer, error) {
	delay := 50 * time.Millisecond
	for {
		busy := false
		if kind == passRead {
			answer, err := s.settled(ctx, file, in)
			if err != nil || answer.done {
				return FetchClaim{}, in, answer, err
			}
			busy = answer.busy
		}
		if !busy {
			claim, claimed, err := s.opts.Store.Claim(ctx, file.ID, populationLease, models.MarkerFileIdentity(file), "", true)
			if err != nil {
				return FetchClaim{}, in, readAnswer{file: file, done: true}, err
			}
			if claimed {
				return claim, in, readAnswer{file: file}, nil
			}
		}
		if kind == passSync {
			return FetchClaim{}, in, readAnswer{file: file, done: true}, nil
		}
		// Another pass holds the file: its state said so, or the claim
		// failed, which only a held lease refuses.
		var err error
		if delay, err = s.waitForFile(ctx, file.ID, delay); err != nil {
			return FetchClaim{}, in, readAnswer{file: file, done: true}, err
		}
		// The pass this read waited for may have followed a change to the
		// settings or the providers, so read them again as a new read would.
		settings, err := s.readSettings(ctx)
		if err != nil {
			return FetchClaim{}, in, readAnswer{file: file, done: true}, err
		}
		next, ok, err := s.prepare(ctx, settings, kind)
		if err != nil {
			return FetchClaim{}, in, readAnswer{file: file, done: true}, err
		}
		if !ok {
			// No pass runs now, but the one waited for may have written the
			// file, so return it as stored.
			stored, err := s.loadStored(ctx, file)
			return FetchClaim{}, in, readAnswer{file: stored, done: true}, err
		}
		in = next
	}
}

// loadStored returns the file as stored now, or file itself when there is no
// loader, the file is gone, or loading it fails.
func (s *PopulationService) loadStored(ctx context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	if s.opts.LoadFile == nil {
		return file, nil
	}
	loaded, err := s.opts.LoadFile(ctx, file.ID)
	if err != nil || loaded == nil {
		return file, err
	}
	return loaded, nil
}

// waitForFile waits until no pass holds the file lease, reading only the
// lease after each pause. Pauses double from delay up to half a second; it
// returns the next one.
func (s *PopulationService) waitForFile(ctx context.Context, fileID int, delay time.Duration) (time.Duration, error) {
	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return delay, ctx.Err()
		case <-timer.C:
		}
		delay = min(2*delay, 500*time.Millisecond)
		if busy, err := s.opts.Store.Busy(ctx, fileID); err != nil || !busy {
			return delay, err
		}
	}
}

// settled answers a read that a pass would leave as it is, reading only. The
// file is reloaded as a pass would; an ineligible or unmatched file, and one
// whose every provider holds a fresh answer already on it or sits in
// cooldown, is answered as stored. In on_demand mode a file whose every
// provider answer is in this replica's memory is answered with the overlay,
// while it is the one this replica's last pass for the file handed off.
// Anything else leaves it to a pass, and a file another pass holds is busy
// in either mode, so the read waits for what that pass leaves.
func (s *PopulationService) settled(ctx context.Context, file *models.MediaFile, in passInputs) (readAnswer, error) {
	// The identity a pass would lease the file under, which claimFile takes
	// from the caller's file.
	leaseIdentity := models.MarkerFileIdentity(file)
	if s.opts.LoadFile != nil {
		loaded, err := s.opts.LoadFile(ctx, file.ID)
		if err != nil {
			return readAnswer{file: file, done: true}, err
		}
		if loaded == nil {
			return readAnswer{file: file, done: true}, nil
		}
		file = loaded
	}
	stored := readAnswer{file: file, done: true}
	eligible, markerImages, err := s.opts.Store.Eligible(ctx, file.ID)
	if err != nil || !eligible {
		return stored, err
	}
	ids, err := s.opts.Resolver.ResolveForFile(ctx, file)
	if err != nil {
		return stored, err
	}
	if !ids.HasAnyID() || (ids.Kind == ItemKindEpisode && (ids.SeasonNumber < 0 || ids.EpisodeNumber <= 0)) {
		return stored, nil
	}
	identity := populationIdentity(file, ids, in.entries)
	if in.storage == OnlineStorageOnDemand {
		// The overlay comes from memory, so the stored state matters only
		// for whether a pass holds the file.
		busy, err := s.opts.Store.Busy(ctx, file.ID)
		if err != nil {
			return stored, err
		}
		if busy {
			return readAnswer{busy: true}, nil
		}
		return s.settledOverlay(ctx, file, identity, in.entries, markerImages)
	}
	providers := make(map[string]string, len(in.entries))
	for _, entry := range in.entries {
		providers[entry.provider.ID()] = providerRevision(entry.provider)
	}
	state, err := s.opts.Store.State(ctx, file.ID, leaseIdentity, identity, providers)
	if err != nil {
		return stored, err
	}
	if state.Busy {
		return readAnswer{busy: true}, nil
	}
	// A file changed since it was loaded, such as by a pass that ended
	// meanwhile, is not the one this state describes, so leave it to a pass,
	// which loads the file under the lease.
	if !state.Idle || !state.FileUpdatedAt.Equal(file.UpdatedAt) {
		return readAnswer{}, nil
	}
	results := make([]providerResult, 0, len(in.entries))
	for _, entry := range in.entries {
		if result, ok := state.Cached[entry.provider.ID()]; ok {
			results = append(results, providerResult{entry: entry, result: result})
		}
	}
	if len(results) == 0 {
		// A pass would find nothing to save.
		return stored, nil
	}
	if len(results) == len(in.entries) && state.Unchecked {
		// A pass would confirm the identity and stamp the file lease, which
		// takes the file out of sync's candidates.
		return readAnswer{}, nil
	}
	if s.opts.WouldWrite == nil {
		return readAnswer{}, nil
	}
	// A pass would write the cached answers under the current provider
	// settings. When that stores nothing new there is nothing to do.
	if write, err := s.opts.WouldWrite(file, s.selectResults(file, results)); err == nil && !write {
		return stored, nil
	}
	// Leave the write, or the error it would report, to a pass.
	return readAnswer{}, nil
}

// settledOverlay answers an on_demand read from this replica's memory when it
// holds every provider's answer and they still make the overlay the last pass
// handed off to players and marker images, with the file's library preparing
// marker images, or not, as it did then, and no marker image waiting for a
// range only a pass can supply again. A pass adds its answers to memory
// together and only once it has checked them against the current settings and
// file, so memory never holds an answer a pass would not show. Such a read
// does not notify players: the pass that handed off the overlay already did,
// and a read that notified later could deliver it after a newer pass's.
func (s *PopulationService) settledOverlay(ctx context.Context, file *models.MediaFile, identity string, entries []fetchEntry, markerImages bool) (readAnswer, error) {
	keys := make([]string, len(entries))
	for i, entry := range entries {
		keys[i] = identity + ":" + entry.provider.ID()
	}
	// One read of memory, so a pass publishing meanwhile cannot leave one
	// provider's old answer beside another's new one, or beside another
	// pass's overlay.
	s.mu.Lock()
	answers, ok := s.memoryAnswers(keys)
	shown, published := s.shown[identity]
	s.mu.Unlock()
	if !ok || !published {
		// No answers, or the last pass's handoff failed.
		return readAnswer{}, nil
	}
	results := make([]providerResult, len(entries))
	for i, entry := range entries {
		results[i] = providerResult{entry: entry, result: answers[i], refreshed: true}
	}
	if err := ctx.Err(); err != nil {
		// As a pass would, show no overlay to a caller that has gone.
		return readAnswer{file: file, done: true}, err
	}
	effective := s.overlay(file, results)
	if !shown.shows(effective, markerImages) {
		// Players and marker images have not seen this overlay: a provider's
		// priority or minimum confidence, the file's stored ranges or path, or
		// the library's marker image setting changed since the last pass, or
		// that pass, a refresh, got only some providers' answers and memory
		// still holds the others' older ones. A pass hands the overlay off
		// under the file lease.
		return readAnswer{}, nil
	}
	if markerImages && markerImageRangesLost(file) {
		// A marker image worker found no snapshot of the ranges the last pass
		// prepared images for: this replica dropped it, or the worker ran on
		// another replica. A pass prepares the images again, which stores the
		// snapshot here and lifts the deferral.
		return readAnswer{}, nil
	}
	return readAnswer{file: effective, changed: true, done: true}, nil
}

// markerImageRangesLost reports whether a worker deferred one of file's
// stored marker images because no provider snapshot held its range.
func markerImageRangesLost(file *models.MediaFile) bool {
	return slices.ContainsFunc(file.MarkerThumbnails, func(image models.MarkerThumbnail) bool {
		return image.ThumbnailLastError == models.MarkerSnapshotExpired
	})
}

// overlay is the file an on_demand pass shows for results: the selected
// answers laid over file, with file's stored ranges fencing marker images.
func (s *PopulationService) overlay(file *models.MediaFile, results []providerResult) *models.MediaFile {
	effective := ApplyResult(file, s.selectResults(file, results))
	effective.MarkerThumbnailBaseSegments = models.EffectiveMarkerSegments(file)
	return effective
}

// shownOverlay is what the last on_demand pass for a file identity handed
// off: the ranges it sent players and prepared marker images for, and the
// stored ranges and path those images were prepared against.
type shownOverlay struct {
	path     string
	segments []models.MarkerSegment
	base     []models.MarkerSegment
	// images are the marker image identities the file's shared inventory held
	// after the handoff prepared it. Another replica that prepares a
	// different overlay replaces that inventory.
	images []string
	// markerImages is whether the file's library prepared marker images when
	// the pass read it. With them off the handoff prepares none, so turning
	// them on leaves the overlay to be prepared again.
	markerImages bool
	expires      time.Time
}

func newShownOverlay(file *models.MediaFile, markerImages bool, expires time.Time) shownOverlay {
	return shownOverlay{
		path:         file.FilePath,
		segments:     models.EffectiveMarkerSegments(file),
		base:         slices.Clone(file.MarkerThumbnailBaseSegments),
		images:       markerImageIdentities(file),
		markerImages: markerImages,
		expires:      expires,
	}
}

// shows reports whether a pass showing file, in a library that prepares
// marker images or not as markerImages says, would hand off nothing new: the
// same ranges over the same base, a marker image inventory that no other
// replica has replaced since, and the same marker image setting.
func (o shownOverlay) shows(file *models.MediaFile, markerImages bool) bool {
	return o.path == file.FilePath && slices.Equal(o.segments, models.EffectiveMarkerSegments(file)) &&
		slices.Equal(o.base, file.MarkerThumbnailBaseSegments) && slices.Equal(o.images, markerImageIdentities(file)) &&
		o.markerImages == markerImages
}

// markerImageIdentities lists, sorted, the identities in file's stored marker
// image inventory.
func markerImageIdentities(file *models.MediaFile) []string {
	ids := make([]string, len(file.MarkerThumbnails))
	for i, image := range file.MarkerThumbnails {
		ids[i] = image.Identity
	}
	slices.Sort(ids)
	return ids
}
