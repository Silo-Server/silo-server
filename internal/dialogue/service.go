package dialogue

import (
	"context"
	"time"
)

// ReadStore is the part of Store a transcript read goes through.
type ReadStore interface {
	Status(ctx context.Context, fileIDs []int, language string) (map[int]Row, time.Time, error)
	Payloads(ctx context.Context, fileIDs []int, language string, each func(fileID int, ident Identity, src Source, payload []byte) error) error
}

// Service reads one file's transcript and queues the one missing.
type Service struct {
	store  ReadStore
	lister *Lister
	queue  Queue
}

// NewService returns a Service that reads through store, lists sources
// through lister and queues builds on queue.
func NewService(store ReadStore, lister *Lister, queue Queue) *Service {
	return &Service{store: store, lister: lister, queue: queue}
}

// fileState is what a read finds a file's transcript to be.
type fileState int

const (
	// stateMissing: a build is wanted.
	stateMissing fileState = iota
	stateReady
	statePreparing
	stateFailed
)

// classify sorts one file by its row, Status's now(), the file's identity, the
// descriptor of its current sources and the payload version of the server
// asking. It is the "missing" rule of Store.Claim read from the other side: a
// file is missing exactly when the claim statement would take it. For a row
// at version R and a server at version V, in order:
//
//  1. No row: missing.
//  2. R > V: failed, whatever the row's state. This server can never read
//     the row and never claims it.
//  3. The identity or source differs from the file's current one: missing.
//  4. R < V: preparing when the row is building under a live lease, since a
//     live lease is never taken for a version alone; otherwise missing (a
//     complete row, an expired lease, a failed row even inside its backoff).
//  5. R = V: the row's own state. The claim statement writes a failed row
//     with retry_after reached and a building row with claim_expires_at
//     reached; a null retry_after or claim_expires_at is never reached.
func classify(row Row, found bool, now time.Time, ident Identity, cur Source, version int) fileState {
	if !found {
		return stateMissing
	}
	if row.Version > version {
		return stateFailed
	}
	if row.Identity != ident || !row.Source.Equal(cur) {
		return stateMissing
	}
	if row.Version < version {
		if row.State == StateBuilding && (row.ClaimExpiresAt == nil || row.ClaimExpiresAt.After(now)) {
			return statePreparing
		}
		return stateMissing
	}
	switch row.State {
	case StateComplete:
		return stateReady
	case StateFailed:
		if row.RetryAfter != nil && !row.RetryAfter.After(now) {
			return stateMissing
		}
		return stateFailed
	case StateBuilding:
		if row.ClaimExpiresAt != nil && !row.ClaimExpiresAt.After(now) {
			return stateMissing
		}
		return statePreparing
	}
	return stateMissing
}
