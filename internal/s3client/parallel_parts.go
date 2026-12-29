package s3client

import (
	"context"
	"errors"
	"io"
	"sync"

	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// parallelParts is the uploader's client for one upload that sends several
// parts at once. Some providers refuse concurrent requests past a limit for
// longer than the SDK retries, which would fail an upload they accept one
// part at a time. After the first part refused that way, that part and the
// ones after it are sent alone.
type parallelParts struct {
	manager.UploadAPIClient
	// mu is held shared by a part sent beside others and exclusively by one
	// sent alone.
	mu sync.RWMutex
	// alone is set once a part outlasted its retries; mu guards it.
	alone bool
}

func (p *parallelParts) UploadPart(ctx context.Context, in *s3.UploadPartInput, optFns ...func(*s3.Options)) (*s3.UploadPartOutput, error) {
	out, sent, err := p.sendBesideOthers(ctx, in, optFns...)
	if sent {
		body, seekable := in.Body.(io.Seeker)
		if !errors.Is(err, ErrThrottled) || !seekable {
			return out, err
		}
		if _, seekErr := body.Seek(0, io.SeekStart); seekErr != nil {
			return nil, errors.Join(err, seekErr)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.alone = true
	return p.UploadAPIClient.UploadPart(ctx, in, optFns...)
}

// sendBesideOthers sends a part unless parts are now sent alone.
func (p *parallelParts) sendBesideOthers(ctx context.Context, in *s3.UploadPartInput, optFns ...func(*s3.Options)) (out *s3.UploadPartOutput, sent bool, err error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.alone {
		return nil, false, nil
	}
	out, err = p.UploadAPIClient.UploadPart(ctx, in, optFns...)
	return out, true, err
}
