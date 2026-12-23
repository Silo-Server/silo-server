package usercollections

import (
	"context"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// mockSyncUserStore holds one stored collection and applies the sync state
// the way the Postgres store does: the next run is written only while the
// stored schedule and next run still match the ones the sync started with.
type mockSyncUserStore struct {
	userstore.UserStore
	stored        userstore.Collection
	replacedItems []userstore.CollectionItemReplacement
	syncState     userstore.UpdateCollectionSyncStateInput
}

func (m *mockSyncUserStore) ReplaceCollectionItems(ctx context.Context, collectionID string, items []userstore.CollectionItemReplacement) error {
	m.replacedItems = items
	return nil
}

func (m *mockSyncUserStore) UpdateCollectionSyncState(ctx context.Context, input userstore.UpdateCollectionSyncStateInput) error {
	if input.RequireLastSyncAt && !equalTimePtr(m.stored.LastSyncAt, input.LastSyncAtAtStart) {
		return nil
	}
	m.syncState = input
	at := input.LastSyncAt
	m.stored.LastSyncAt, m.stored.LastSyncStatus, m.stored.LastSyncMessage, m.stored.ItemCount = &at, input.Status, input.Message, input.ItemCount
	if equalPtr(m.stored.SyncSchedule, input.ScheduleAtStart) && equalTimePtr(m.stored.NextSyncAt, input.NextSyncAtAtStart) {
		m.stored.NextSyncAt = input.NextSyncAt
	}
	return nil
}

func (m *mockSyncUserStore) GetCollection(ctx context.Context, id string) (*userstore.Collection, error) {
	c := m.stored
	return &c, nil
}

func equalPtr(a, b *string) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

func equalTimePtr(a, b *time.Time) bool {
	return (a == nil) == (b == nil) && (a == nil || a.Equal(*b))
}
