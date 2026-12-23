package blobstore

import (
	"context"
	"errors"
)

// ErrCheckedDeleteUnsupported is returned by DeleteChecked for a store that
// cannot run a check before its deletes. Nothing is deleted.
var ErrCheckedDeleteUnsupported = errors.New("blobstore: store does not support checked deletes")

// CheckedDeleter is a store that deletes keys behind a guard. DeleteChecked
// deletes exactly keys and runs check after every wait it takes (a fence or
// a request semaphore) and immediately before it sends each batch. A check
// error stops the delete before that batch and comes back unchanged, with
// the count already deleted.
type CheckedDeleter interface {
	DeleteChecked(ctx context.Context, keys []string, check func(context.Context) error) (int, error)
}

// DeleteChecked deletes exactly keys from store under check. A store that is
// not a CheckedDeleter is refused with ErrCheckedDeleteUnsupported and
// nothing is deleted, as is a nil check: the guard fails closed.
func DeleteChecked(ctx context.Context, store Store, keys []string, check func(context.Context) error) (int, error) {
	if check == nil {
		return 0, errors.New("blobstore: checked delete without a check")
	}
	deleter, ok := store.(CheckedDeleter)
	if !ok {
		return 0, ErrCheckedDeleteUnsupported
	}
	return deleter.DeleteChecked(ctx, keys, check)
}
