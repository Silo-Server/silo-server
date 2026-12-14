package blobstore

import (
	"context"
	"errors"
)

// ErrCheckedPutUnsupported is returned by PutChecked for a store that cannot
// run a check before its write. Nothing is written.
var ErrCheckedPutUnsupported = errors.New("blobstore: store does not support checked puts")

// CheckedPutter is a store that writes one key behind a guard. PutChecked runs
// check after every wait it takes (a fence or a request semaphore) and
// immediately before it sends the write. A check error writes nothing and
// comes back unchanged. A request already sent, an SDK retry of it included,
// is not covered.
type CheckedPutter interface {
	PutChecked(ctx context.Context, key string, data []byte, check func(context.Context) error) error
}

// PutChecked writes data to key in store under check. A store that is not a
// CheckedPutter is refused with ErrCheckedPutUnsupported and nothing is
// written, as is a nil check: the guard fails closed.
func PutChecked(ctx context.Context, store Store, key string, data []byte, check func(context.Context) error) error {
	if check == nil {
		return errors.New("blobstore: checked put without a check")
	}
	putter, ok := store.(CheckedPutter)
	if !ok {
		return ErrCheckedPutUnsupported
	}
	return putter.PutChecked(ctx, key, data, check)
}
