package s3client

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"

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
	mu        sync.RWMutex
	throttled atomic.Bool
}

func (p *parallelParts) UploadPart(ctx context.Context, in *s3.UploadPartInput, optFns ...func(*s3.Options)) (*s3.UploadPartOutput, error) {
	if !p.throttled.Load() {
		p.mu.RLock()
		out, err := p.UploadAPIClient.UploadPart(ctx, in, optFns...)
		p.mu.RUnlock()
		body, seekable := in.Body.(io.Seeker)
		if !errors.Is(err, ErrThrottled) || !seekable {
			return out, err
		}
		p.throttled.Store(true)
		if _, seekErr := body.Seek(0, io.SeekStart); seekErr != nil {
			return nil, errors.Join(err, seekErr)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.UploadAPIClient.UploadPart(ctx, in, optFns...)
}
