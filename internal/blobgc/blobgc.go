// Package blobgc deletes derived objects that nothing references any more:
// images the server generates from media files, such as chapter thumbnails,
// whose rows are gone. It never touches artwork, which the artwork revision
// collector and storage sweep in internal/metadata own.
//
// Work flows through the blob_gc_queue table. Database triggers queue the
// prefix of each deleted media file's images, so every deletion path is
// covered, including cascades. The Collector deletes due prefixes. The
// Sweeper walks storage for objects whose rows vanished without being queued
// (before the triggers existed, or when a write outlived its row) and queues
// them too.
//
// Each namespace's owner decides how its keys group into deletable prefixes
// and which prefixes are still live; blobgc deletes only prefixes that a
// namespace claims and reports dead.
package blobgc

import (
	"context"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/blobstore"
)

// Querier is the query surface of a collector transaction or a sweep's locked
// connection. Namespace liveness checks must use it without acquiring another
// connection from the pool.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// Namespace is a key namespace whose objects blobgc may delete.
type Namespace struct {
	// Root is the namespace's key prefix, such as "chapter-images/".
	Root string
	// Group returns the deletable prefix an object key belongs to, such as
	// "chapter-images/42/", or false for a key the namespace does not
	// recognize, which is never deleted. Directory groups end in "/";
	// individual objects return their exact key without a trailing slash.
	Group func(key string) (string, bool)
	// Live reports which of prefixes something still references. An error
	// stops the collector and the sweep: neither deletes on a guess.
	Live func(ctx context.Context, db Querier, prefixes []string) (map[string]bool, error)
	// Store holds the namespace's objects when they live outside the store
	// its collector or sweep was given, such as a private bucket. Nil uses
	// that store.
	Store Store
}

// storeOr returns the store holding ns's objects, fallback when it names none.
func (ns Namespace) storeOr(fallback Store) Store {
	if ns.Store != nil {
		return ns.Store
	}
	return fallback
}

// Store is the storage surface blobgc needs.
type Store interface {
	Delete(ctx context.Context, keys []string) (int, error)
	Stat(ctx context.Context, key string) (blobstore.ObjectInfo, error)
	DeletePrefix(ctx context.Context, prefix string) (int, error)
	List(ctx context.Context, prefix, cursor string, limit int) ([]blobstore.ObjectInfo, string, error)
}

// namespaceFor returns the namespace that owns prefix.
func namespaceFor(namespaces []Namespace, prefix string) (Namespace, bool) {
	if i := namespaceIndex(namespaces, prefix); i >= 0 {
		return namespaces[i], true
	}
	return Namespace{}, false
}

// namespaceIndex returns the index of the namespace that owns prefix, or -1.
func namespaceIndex(namespaces []Namespace, prefix string) int {
	return slices.IndexFunc(namespaces, func(ns Namespace) bool {
		if !strings.HasPrefix(prefix, ns.Root) {
			return false
		}
		group, ok := ns.Group(prefix)
		return ok && group == prefix
	})
}
