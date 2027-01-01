package handlers

import (
	"context"
	"slices"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// OnNowSources says whether a profile sees the channels an On Now row on
// Home shows.
type OnNowSources interface {
	// LiveTVAllowed says live TV is on and the profile may watch it.
	LiveTVAllowed(ctx context.Context, scope access.Scope) (bool, error)
	// OnNowSourceVisible says the profile, which LiveTVAllowed has let
	// through, is shown the source's channels.
	OnNowSourceVisible(ctx context.Context, scope access.Scope, source tv.HomeRowSource) (bool, error)
}

// TVOnNowSources is OnNowSources from the TV settings and projection: live
// TV is on, the profile may watch it (getTVCapabilities' allowed), and the
// row's collection or group is one the profile is shown. Favorites are any
// profile's own, so they need live TV alone.
type TVOnNowSources struct {
	Settings  *TVSettingsHandler
	Projector *tv.Projector
}

func (s TVOnNowSources) LiveTVAllowed(ctx context.Context, scope access.Scope) (bool, error) {
	if s.Settings == nil || s.Projector == nil {
		return false, nil
	}
	capability, err := s.Settings.TVCapability(ctx)
	if err != nil || !capability.Enabled {
		return false, err
	}
	profile, err := s.Settings.TVProfileCapability(ctx, scope, capability)
	return err == nil && profile.Allowed, err
}

func (s TVOnNowSources) OnNowSourceVisible(ctx context.Context, scope access.Scope, source tv.HomeRowSource) (bool, error) {
	switch source.Source {
	case tv.HomeRowCollection:
		collections, _, err := s.Projector.VisibleCollections(ctx, scope, tv.CollectionQuery{})
		return slices.ContainsFunc(collections, func(c tv.VisibleCollection) bool { return c.ID == source.CollectionID }), err
	case tv.HomeRowGroup:
		return s.Projector.ListsGroup(ctx, scope, source.Group)
	default:
		return true, nil
	}
}
