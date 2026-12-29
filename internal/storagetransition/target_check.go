package storagetransition

import (
	"crypto/tls"
	"errors"
	"net"
	"strings"
	"syscall"

	"github.com/aws/smithy-go"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/s3client"
)

// targetCheckError is a failed check of a transition's destination. Its text
// is for the server log and the job's internal error; only its reason is safe
// to show.
type targetCheckError struct {
	error
	reason string
}

func newTargetCheckError(target blobstore.Store, err error) error {
	return &targetCheckError{error: err, reason: targetFailureReason(target, err)}
}

func (e *targetCheckError) Unwrap() error { return e.error }

// StorageTransitionFailureReason is empty when the cause isn't one an
// administrator can be told how to fix.
func (e *targetCheckError) StorageTransitionFailureReason() string { return e.reason }

func targetFailureReason(target blobstore.Store, err error) string {
	if strings.HasPrefix(target.Identity(), blobstore.BackendS3+"|") {
		return s3TargetFailureReason(err)
	}
	switch {
	// Not fs.ErrPermission, which also matches EPERM: a share whose files belong
	// to another user answers that to a chmod after it took the write.
	case errors.Is(err, syscall.EACCES):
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
	case s3client.AccessDenied(err):
		return adminjob.StorageTargetAccessDenied
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		// The endpoint answered. Only the log says what is wrong with its certificate.
		return ""
	}
	// A timeout outside a request, such as a delete that ran out of time, is a
	// net.Error too, but it doesn't mean the endpoint can't be reached.
	if request, ok := errors.AsType[*smithy.OperationError](err); ok && s3client.HTTPStatus(err) == 0 {
		if _, ok := errors.AsType[net.Error](request); ok {
			return adminjob.StorageTargetUnreachable
		}
	}
	return ""
}
