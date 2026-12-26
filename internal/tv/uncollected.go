package tv

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/Silo-Server/silo-server/internal/access"
)

// lineupUncollected are the channels the profile lists that no collection it
// is shown holds, worked out on first use and shared by every copy of the
// lineup: what On Now's shelf of the channels in no collection reads
// (ChannelQuery.Uncollected), without a client holding every collection's
// channel ids.
type lineupUncollected struct {
	once sync.Once
	// places are those channels, as places in lineup order.
	places []int32
	// collected is a bitset of the listed channels a shown collection holds.
	collected []uint64
	// bytes is what places and collected hold, counted in the view's cost
	// once worked out.
	bytes atomic.Int64
}

// uncollected returns the places of the listed channels in no collection the
// profile is shown, in lineup order, and a bitset of those in one. Both are
// shared: read them.
func (l lineup) uncollected() (places []int32, collected []uint64) {
	if l.outside == nil || l.base == nil {
		return []int32{}, nil
	}
	built := false
	l.outside.once.Do(func() {
		bits := make([]uint64, (len(l.base.channels)+63)/64)
		for _, collection := range l.collections {
			for _, id := range collection.ChannelIDs {
				if place, ok := l.base.index[id]; ok && l.lists(place) {
					bits[place/64] |= 1 << (place % 64)
				}
			}
		}
		out := []int32{}
		for k := range l.listedLen() {
			if place := l.listedAt(k); !hasBit(bits, place) {
				out = append(out, place)
			}
		}
		l.outside.places, l.outside.collected = out, bits
		l.outside.bytes.Store(int64(4*len(out) + 8*len(bits)))
		built = true
	})
	// The view grew: the cache is told, as for its groups and search index.
	if built {
		l.base.grown()
	}
	return l.outside.places, l.outside.collected
}

// VisibleCollectionList is VisibleCollections with how many channels the
// profile lists that no collection it is shown holds (the length of the list
// a ChannelQuery with Uncollected answers), both from one read of its
// lineup. The count is of the collections the profile is shown, whether
// query adds the ones it hid or not.
func (p *Projector) VisibleCollectionList(ctx context.Context, scope access.Scope, query CollectionQuery) (collections []VisibleCollection, lineupRevision string, uncollected int, err error) {
	l, err := p.queryLineup(ctx, scope, ChannelQuery{IncludePersonal: query.IncludePersonal})
	if err != nil {
		return nil, "", 0, err
	}
	places, _ := l.uncollected()
	collections, revision := l.visibleCollections(query)
	count := len(places)
	if query.IncludePersonal {
		count += len(l.viewer.personal)
	}
	return collections, revision, count, nil
}
