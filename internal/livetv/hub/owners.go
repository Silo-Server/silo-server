package hub

import (
	"context"
	"sync"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

var _ livetv.Owners = (*Owners)(nil)

// Owners counts ingests in memory on the server holding the PostgreSQL lease.
// All API servers route live requests to it.
//
// Every count it keeps is derived from its claims, under one lock: a claim
// takes one stream of its source, and Release gives back exactly what the
// claim it names took. Releasing a claim twice, or one it does not hold, gives
// back nothing.
type Owners struct {
	id string

	mu       sync.Mutex
	claims   map[string]ownerClaim // by channel id
	bySource map[string]int
}

type ownerClaim struct{ ingestID, sourceID string }

// NewOwners makes the in-memory Owners under a new owner id.
func NewOwners() *Owners {
	return &Owners{id: "owner-" + uuid.NewString(), claims: map[string]ownerClaim{}, bySource: map[string]int{}}
}

func (o *Owners) OwnerID() string { return o.id }

// Claim is livetv.Owners.Claim.
func (o *Owners) Claim(_ context.Context, channelID, ingestID string, limits livetv.ClaimLimits) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, held := o.claims[channelID]; held {
		return livetv.ErrOwnerUnreachable
	}
	if limits.SourceLimit > 0 && o.bySource[limits.SourceID] >= limits.SourceLimit {
		return &livetv.LimitError{Scope: livetv.LimitSource}
	}
	o.claims[channelID] = ownerClaim{ingestID: ingestID, sourceID: limits.SourceID}
	o.bySource[limits.SourceID]++
	return nil
}

// Release gives up the claim held under ingestID.
func (o *Owners) Release(_ context.Context, channelID, ingestID string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	held, ok := o.claims[channelID]
	if !ok || held.ingestID != ingestID {
		return nil
	}
	delete(o.claims, channelID)
	if o.bySource[held.sourceID]--; o.bySource[held.sourceID] <= 0 {
		delete(o.bySource, held.sourceID)
	}
	return nil
}

// Usage is what the claims hold now, in all and by source.
type Usage struct {
	Claims   int
	BySource map[string]int
}

// Usage reports what is held now, for tests.
func (o *Owners) Usage() Usage {
	o.mu.Lock()
	defer o.mu.Unlock()
	by := make(map[string]int, len(o.bySource))
	for k, v := range o.bySource {
		by[k] = v
	}
	return Usage{Claims: len(o.claims), BySource: by}
}
