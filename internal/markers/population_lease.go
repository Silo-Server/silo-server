package markers

import (
	"context"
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

// readAnswer is the file a read returns without a pass, which changes
// nothing. done is false when a pass has work to do, and busy when another
// pass holds the file, so leasing it now would fail.
type readAnswer struct {
	file *models.MediaFile
	done bool
	busy bool
}

// claimFile leases the file for a pass that has work to do. Before each
// attempt a stored-mode read checks whether the file is settled, so a read
// that finds nothing to fetch or write returns at once without the lease, and
// a read waiting behind another pass returns as soon as that pass has stored
// its answers. While another pass holds the file, such a read checks only the
// lease. Once the lease is free it reads the settings and providers again, and
// the pass runs under the inputs claimFile returns; when they now rule a pass
// out, it returns the file as stored. An on_demand read, an explicit refresh
// and a sync go straight to the lease; a read or refresh retries it after a
// pause while another pass holds the file.
func (s *PopulationService) claimFile(ctx context.Context, file *models.MediaFile, in passInputs, kind passKind) (FetchClaim, passInputs, readAnswer, error) {
	delay := 50 * time.Millisecond
	for {
		storedRead := kind == passRead && in.storage == OnlineStorageStored
		busy := false
		if storedRead {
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
		if !storedRead {
			if delay, err = pause(ctx, delay); err != nil {
				return FetchClaim{}, in, readAnswer{file: file, done: true}, err
			}
			continue
		}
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
		var err error
		if delay, err = pause(ctx, delay); err != nil {
			return delay, err
		}
		if busy, err := s.opts.Store.Busy(ctx, fileID); err != nil || !busy {
			return delay, err
		}
	}
}

// pause waits for delay and returns the next pause, twice as long up to half
// a second, or the context's error.
func pause(ctx context.Context, delay time.Duration) (time.Duration, error) {
	timer := time.NewTimer(delay)
	select {
	case <-ctx.Done():
		timer.Stop()
		return delay, ctx.Err()
	case <-timer.C:
	}
	return min(2*delay, 500*time.Millisecond), nil
}

// settled answers a stored-mode read that a pass would leave as it is,
// reading only. The file is reloaded as a pass would; an ineligible or
// unmatched file, and one whose every provider holds a fresh answer already on
// it or sits in cooldown, is answered as stored. Anything else leaves it to a
// pass, and a file another pass holds is busy, so the read waits for what that
// pass leaves.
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
	eligible, err := s.opts.Store.Eligible(ctx, file.ID)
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
