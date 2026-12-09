package blobstore

import (
	"context"
	"errors"
	"io"
	"time"
)

var (
	// ErrNotModified reports a conditional read whose validator matched the
	// stored object (HTTP 304). No object bytes were transferred.
	ErrNotModified = errors.New("blobstore: object not modified")
	// ErrRangeNotSatisfiable reports a byte-range read outside the object's
	// bounds (HTTP 416).
	ErrRangeNotSatisfiable = errors.New("blobstore: range not satisfiable")
	// ErrOptionsRejected reports a conditional or ranged read that the backend
	// refused because of the options themselves (a non-compliant 412, or a
	// 400 or 501 for an unsupported header). A plain Get may still succeed.
	ErrOptionsRejected = errors.New("blobstore: read options rejected")
)

// GetOptions carries HTTP conditional and byte-range parameters for GetWith.
type GetOptions struct {
	// IfNoneMatch forwards a single entity tag to the storage backend.
	IfNoneMatch string
	// IfModifiedSince forwards an HTTP modification timestamp to the backend.
	IfModifiedSince time.Time
	// Range forwards a single HTTP byte range (for example "bytes=0-1023").
	Range string
}

// IsZero reports whether opts asks for nothing beyond a plain Get.
func (o GetOptions) IsZero() bool {
	return o.IfNoneMatch == "" && o.IfModifiedSince.IsZero() && o.Range == ""
}

// GetResult describes a conditional or ranged object read.
type GetResult struct {
	Info ObjectInfo
	// Partial is true when the backend returned a byte slice (HTTP 206) rather
	// than the full object. Info.Size then holds the total object size when
	// known (or -1 if unknown), ContentRange holds the Content-Range header,
	// and RangeLength is the byte length of the returned stream.
	Partial      bool
	ContentRange string
	RangeLength  int64
}

// ConditionalGetter is an optional Store capability implemented by backends
// (such as S3) that evaluate HTTP preconditions and byte ranges server-side
// without transferring unneeded bytes.
type ConditionalGetter interface {
	GetWith(ctx context.Context, key string, opts GetOptions) (io.ReadCloser, GetResult, error)
}

// SupportsConditionalGet reports whether store (or a wrapper chain around it)
// implements ConditionalGetter natively.
func SupportsConditionalGet(store Store) bool {
	for store != nil {
		if probe, ok := store.(interface{ SupportsConditionalGet() bool }); ok {
			return probe.SupportsConditionalGet()
		}
		if _, ok := store.(ConditionalGetter); ok {
			return true
		}
		u, ok := store.(interface{ unwrapStore() Store })
		if !ok {
			return false
		}
		store = u.unwrapStore()
	}
	return false
}

// GetWith performs a conditional or byte-range read when store (or a store it
// wraps) implements ConditionalGetter, falling back to store.Get otherwise.
// When all options in opts are empty, it calls store.Get directly.
func GetWith(ctx context.Context, store Store, key string, opts GetOptions) (io.ReadCloser, GetResult, error) {
	if !opts.IsZero() {
		if getter := findConditionalGetter(store); getter != nil {
			return getter.GetWith(ctx, key, opts)
		}
	}
	reader, info, err := store.Get(ctx, key)
	return reader, GetResult{Info: info}, err
}

// findConditionalGetter returns the first ConditionalGetter in store's wrapper
// chain. It unwraps only this package's wrappers (fencedStore, recordingStore),
// and only because they override writes and inherit Get and Stat. A wrapper
// that changes reads must not be unwrapped here: GetWith would reach past its
// Get. Give such a wrapper its own GetWith, as jellycompat's budgetStore has.
func findConditionalGetter(store Store) ConditionalGetter {
	for store != nil {
		if getter, ok := store.(ConditionalGetter); ok {
			return getter
		}
		u, ok := store.(interface{ unwrapStore() Store })
		if !ok {
			return nil
		}
		store = u.unwrapStore()
	}
	return nil
}
