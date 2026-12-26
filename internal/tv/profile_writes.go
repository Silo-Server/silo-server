package tv

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/Silo-Server/silo-server/internal/access"
)

// The writes a profile makes to its own TV state: its favorites and the
// collections it hides from its own lists. They are the scope's profile's
// and nobody else's: every statement is keyed by the scope's account and
// profile, and a scope that names no profile of its account writes nothing.
//
// Marking is checked against the profile's projection, the same one its reads
// answer from. A profile marks only a channel it may see and hides only a
// collection it would be shown; anything else is ErrNotFound, whether or not
// it exists, and both cost the same statements: the projection is read, the
// id is looked up in it in memory, and nothing asks the database about the id
// itself.
//
// Unmarking is not checked against the projection. It deletes the profile's
// own row for the id, if there is one, and answers the same whatever the id
// names, so it tells nothing about the id and a profile can always take back
// a mark on a channel or collection it has since lost. It is refused only
// for a profile that may not use TV channels at all, which depends on the
// profile and not on the id.
//
// The projection is read in one snapshot and the row is written after it. A
// channel that leaves the projection in between keeps a mark that shows
// nowhere: a mark is never access (see lineupFor), the projection leaves out
// a mark on anything the profile does not see, and the row goes when the
// channel, the collection or the profile does. The marks a profile can hold
// are bounded the same way: at most one per channel and per collection that
// exists.

// SetFavorite marks channelID as a favorite of the scope's profile, or takes
// the mark away. Doing either twice changes nothing.
func (p *Projector) SetFavorite(ctx context.Context, scope access.Scope, channelID string, favorite bool) error {
	v, err := p.markingViewer(ctx, scope, func(l lineup) error {
		if !favorite {
			return nil
		}
		_, err := l.channel(channelID)
		return err
	})
	if err != nil {
		return err
	}
	if !favorite {
		return p.repo.RemoveFavorite(ctx, v.userID, v.profileID, storableID(channelID))
	}
	return goneSince(p.repo.AddFavorite(ctx, v.userID, v.profileID, channelID))
}

// SetCollectionHidden hides collectionID from the scope's profile's own
// lists, or shows it again. Doing either twice changes nothing: a collection
// the profile has hidden is still one it can hide.
func (p *Projector) SetCollectionHidden(ctx context.Context, scope access.Scope, collectionID string, hidden bool) error {
	v, err := p.markingViewer(ctx, scope, func(l lineup) error {
		if _, ok := l.hideable[collectionID]; hidden && !ok {
			return ErrNotFound
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !hidden {
		return p.repo.ShowCollection(ctx, v.userID, v.profileID, storableID(collectionID))
	}
	return goneSince(p.repo.HideCollection(ctx, v.userID, v.profileID, collectionID))
}

// markingViewer is the scope's profile, once its projection as the database
// has it now (withVerifiedLineup) says that it may use TV channels and may
// says that it may make the mark.
func (p *Projector) markingViewer(ctx context.Context, scope access.Scope, may func(lineup) error) (viewer, error) {
	var v viewer
	err := p.withVerifiedLineup(ctx, scope, func(_ *Repository, l lineup) error {
		if !l.allowed() {
			return ErrNotFound
		}
		v = l.viewer
		return may(l)
	})
	return v, err
}

// allowed reports whether the lineup's profile may use TV channels: it is a
// profile of the scope's account, and a child profile, or one whose
// allowances limit it, sees at least one channel (ProfileCapability.Allowed).
func (l lineup) allowed() bool {
	return l.viewer.profileID != "" && (!l.viewer.limitedByAccess() || l.seenLen() > 0)
}

// goneSince reads a mark's write that found its channel, collection or
// profile deleted since the projection was read: it is not there to mark.
func goneSince(err error) error {
	if errors.Is(err, ErrInvalidInput) {
		return ErrNotFound
	}
	return err
}

// storableID is id as a statement can carry it. PostgreSQL refuses text that
// is not UTF-8 or holds a NUL; no row has an empty id, so such an id is
// looked up as that one and the statement still runs.
func storableID(id string) string {
	if !utf8.ValidString(id) || strings.ContainsRune(id, 0) {
		return ""
	}
	return id
}
