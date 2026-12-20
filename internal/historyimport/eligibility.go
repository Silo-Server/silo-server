package historyimport

import (
	"context"
	"errors"
)

// WatchHistoryOffer says whether the introduction's "Bring your watch
// history" step, and Settings → Getting started's matching task, is offered
// to a profile, and what it may show.
type WatchHistoryOffer struct {
	// Offered: the policy isn't off for this profile and at least one way
	// to import remains. Every other field is false or empty when it is
	// false.
	Offered bool
	// AdminSources: people may import from the sources an admin set up, and
	// at least one they can use on their own (Emby or Plex) is enabled.
	AdminSources bool
	// OwnServers: people may sign in to their own Plex, Emby or Jellyfin
	// server or account.
	OwnServers bool
	// WatchProviders are the keys, among the installed import-capable watch
	// providers the caller passed, that the policy allows, in the order
	// given.
	WatchProviders []string
}

// WatchHistoryOfferFor decides the offer for a profile of the account. It
// is not offered to a child profile, nor when the policy turns personal
// imports off (watch providers included: the step reads as one offer), nor
// when nothing remains to import from: no own servers allowed, no enabled
// admin source and no allowed provider. Watch-provider syncs follow only
// their per-provider block, as before; this decides the offer alone.
// importProviders are the keys of the installed watch providers that can
// import history; this package doesn't know them.
//
// A child profile and a policy that refuses everything are answers, not
// errors. A failed read of the policy, the profile or the sources is an
// error, and the caller leaves the step out rather than offer it on a guess.
func (s *Service) WatchHistoryOfferFor(ctx context.Context, userID int, profileID string, importProviders []string) (WatchHistoryOffer, error) {
	if s == nil {
		return WatchHistoryOffer{}, nil
	}
	switch err := s.AdmitPersonalProfile(ctx, userID, profileID); {
	case errors.Is(err, ErrChildProfileImport):
		return WatchHistoryOffer{}, nil
	case err != nil:
		return WatchHistoryOffer{}, err
	}
	policy, err := s.personalPolicy.Read(ctx)
	if err != nil {
		return WatchHistoryOffer{}, err
	}
	if !policy.AdminSourcesAllowed() {
		// Personal imports are off: no source read is needed.
		return WatchHistoryOffer{}, nil
	}
	sources, err := s.repo.ListEnabledSources(ctx)
	if err != nil {
		return WatchHistoryOffer{}, err
	}
	return watchHistoryOffer(policy, PersonallyUsableSources(sources), importProviders), nil
}

// PersonalSourceUsable reports whether a person can import from an admin's
// source of sourceType on their own (createHistoryImportRun with source_id):
// Emby with their own user name, Plex with their own plex.tv sign-in or
// token. A Jellyfin source has no such path; only an admin-run import reads
// it.
func PersonalSourceUsable(sourceType string) bool {
	return sourceType == SourceTypeEmby || sourceType == SourceTypePlex
}

// PersonallyUsableSources counts the sources a person can import from on
// their own.
func PersonallyUsableSources(sources []Source) int {
	n := 0
	for _, source := range sources {
		if PersonalSourceUsable(source.SourceType) {
			n++
		}
	}
	return n
}

// watchHistoryOffer is WatchHistoryOfferFor's decision for a profile that
// isn't a child, given the policy, how many admin sources are enabled and
// the installed import-capable watch providers.
func watchHistoryOffer(policy PersonalPolicy, enabledSources int, importProviders []string) WatchHistoryOffer {
	if !policy.AdminSourcesAllowed() {
		return WatchHistoryOffer{}
	}
	offer := WatchHistoryOffer{AdminSources: enabledSources > 0, OwnServers: policy.OwnServersAllowed()}
	for _, key := range importProviders {
		if policy.WatchProviderAllowed(key) {
			offer.WatchProviders = append(offer.WatchProviders, key)
		}
	}
	offer.Offered = offer.AdminSources || offer.OwnServers || len(offer.WatchProviders) > 0
	if !offer.Offered {
		return WatchHistoryOffer{}
	}
	return offer
}
