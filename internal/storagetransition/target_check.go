package storagetransition

import (
	"errors"
	"io/fs"
	"net"
	"net/http"
	"strings"
	"syscall"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/s3client"
)

// targetCheckError is a failed check of a transition's destination. Its text is
// for logs; its reason is safe to show.
type targetCheckError struct {
	message string
	reason  string
	err     error
}

func newTargetCheckError(message string, target blobstore.Store, err error) error {
	return &targetCheckError{message: message, reason: targetFailureReason(target, err), err: err}
}

func (e *targetCheckError) Error() string { return e.message + ": " + e.err.Error() }
func (e *targetCheckError) Unwrap() error { return e.err }

// StorageTransitionFailureReason is empty when the cause isn't one an
// administrator can be told how to fix.
func (e *targetCheckError) StorageTransitionFailureReason() string { return e.reason }

func targetFailureReason(target blobstore.Store, err error) string {
	if strings.HasPrefix(target.Identity(), blobstore.BackendS3+"|") {
		return s3TargetFailureReason(err)
	}
	switch {
	case errors.Is(err, fs.ErrPermission):
		return adminjob.StorageTargetNotWritable
	case errors.Is(err, syscall.EROFS):
		return adminjob.StorageTargetReadOnly
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return adminjob.StorageTargetFull
	}
	return ""
}

func s3TargetFailureReason(err error) string {
	// A HEAD response has no body, so its code is only the HTTP status name.
	switch code := s3client.ErrorCode(err); {
	case code == "NoSuchBucket", code == "NotFound":
		return adminjob.StorageTargetBucketNotFound
	case s3client.HTTPStatus(err) == http.StatusForbidden:
		return adminjob.StorageTargetAccessDenied
	}
	if _, ok := errors.AsType[net.Error](err); ok && s3client.HTTPStatus(err) == 0 {
		return adminjob.StorageTargetUnreachable
	}
	return ""
}
