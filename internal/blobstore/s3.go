package blobstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/s3client"
)

type S3 struct{ client *s3client.Client }

func NewS3(client *s3client.Client) *S3 { return &S3{client: client} }

// cacheControlFor is the Cache-Control an object at key is stored with, or ""
// for none. The caching policy decides from the key's shape alone; a key under
// an unserved namespace is never artwork, so it gets no header even when its
// shape matches a class.
func cacheControlFor(key string) string {
	if Unserved(key) {
		return ""
	}
	return artworkkey.CacheControl(key)
}

func putOptionsFor(key string) s3client.PutOptions {
	return s3client.PutOptions{CacheControl: cacheControlFor(key)}
}

func (s *S3) Put(ctx context.Context, key string, data []byte) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	return s.client.PutObjectWith(ctx, s.client.Bucket(), key, data, putOptionsFor(key))
}

// PutChecked writes data as Put does, running check once after the client's
// mutation semaphore is taken, before the request is sent.
func (s *S3) PutChecked(ctx context.Context, key string, data []byte, check func(context.Context) error) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	return s.client.PutObjectChecked(ctx, s.client.Bucket(), key, data, putOptionsFor(key), check)
}
func (s *S3) PutStream(ctx context.Context, key string, r io.Reader, contentType string) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	// A part size of 0 uses the client's default part size.
	return s.client.PutObjectStreamPartsWith(ctx, s.client.Bucket(), key, r, contentType, 0, putOptionsFor(key))
}

// PutStreamParts streams an object as a multipart upload of partSize-byte
// parts, for objects too large for the default part size's part count,
// sending up to concurrency parts at once (see s3client.PutOptions).
func (s *S3) PutStreamParts(ctx context.Context, key string, r io.Reader, contentType string, partSize int64, concurrency int) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	opts := putOptionsFor(key)
	opts.Concurrency = concurrency
	return s.client.PutObjectStreamPartsWith(ctx, s.client.Bucket(), key, r, contentType, partSize, opts)
}
func (s *S3) Get(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error) {
	if err := ValidateKey(key); err != nil {
		return nil, ObjectInfo{}, err
	}
	r, info, err := s.client.GetObjectStreamInfo(ctx, s.client.Bucket(), key)
	if errors.Is(err, s3client.ErrNotFound) {
		return nil, ObjectInfo{}, ErrNotFound
	}
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	return r, fromS3ObjectInfo(info), nil
}

// GetWith forwards HTTP preconditions and single byte ranges directly to S3
// GetObject so 304 cache hits transfer 0 body bytes and Range reads pull only
// the requested slice.
func (s *S3) GetWith(ctx context.Context, key string, opts GetOptions) (io.ReadCloser, GetResult, error) {
	if err := ValidateKey(key); err != nil {
		return nil, GetResult{}, err
	}
	r, res, err := s.client.GetObjectStreamWith(ctx, s.client.Bucket(), key, s3client.GetOptions{
		IfNoneMatch:     opts.IfNoneMatch,
		IfModifiedSince: opts.IfModifiedSince,
		Range:           opts.Range,
	})
	out := GetResult{
		Info:         fromS3ObjectInfo(res.Info),
		Partial:      res.Partial,
		ContentRange: res.ContentRange,
		RangeLength:  res.RangeLength,
	}
	switch {
	case errors.Is(err, s3client.ErrNotFound):
		return nil, GetResult{}, ErrNotFound
	case errors.Is(err, s3client.ErrNotModified):
		return nil, out, ErrNotModified
	case errors.Is(err, s3client.ErrRangeNotSatisfiable):
		return nil, out, ErrRangeNotSatisfiable
	case errors.Is(err, s3client.ErrOptionsRejected):
		return nil, GetResult{}, fmt.Errorf("%w: %w", ErrOptionsRejected, err)
	case err != nil:
		return nil, GetResult{}, err
	}
	return r, out, nil
}
func (s *S3) Stat(ctx context.Context, key string) (ObjectInfo, error) {
	if err := ValidateKey(key); err != nil {
		return ObjectInfo{}, err
	}
	info, err := s.client.HeadObject(ctx, s.client.Bucket(), key)
	if err != nil {
		if errors.Is(err, s3client.ErrNotFound) {
			return ObjectInfo{}, ErrNotFound
		}
		return ObjectInfo{}, err
	}
	return fromS3ObjectInfo(info), nil
}
func (s *S3) Delete(ctx context.Context, keys []string) (int, error) {
	for _, key := range keys {
		if err := ValidateKey(key); err != nil {
			return 0, err
		}
	}
	return s.client.DeleteObjects(ctx, s.client.Bucket(), keys)
}

// DeleteChecked deletes keys as Delete does, running check before each batch
// request the client sends.
func (s *S3) DeleteChecked(ctx context.Context, keys []string, check func(context.Context) error) (int, error) {
	for _, key := range keys {
		if err := ValidateKey(key); err != nil {
			return 0, err
		}
	}
	return s.client.DeleteObjectsChecked(ctx, s.client.Bucket(), keys, check)
}
func (s *S3) DeletePrefix(ctx context.Context, prefix string) (int, error) {
	prefix = strings.TrimSuffix(prefix, "/")
	if err := ValidateKey(prefix); err != nil {
		return 0, err
	}
	return s.client.DeletePrefix(ctx, s.client.Bucket(), prefix+"/")
}
func (s *S3) List(ctx context.Context, prefix, cursor string, limit int) ([]ObjectInfo, string, error) {
	prefix = strings.TrimSuffix(prefix, "/")
	if prefix != "" {
		if err := ValidateKey(prefix); err != nil {
			return nil, "", err
		}
	}
	if prefix != "" {
		prefix += "/"
	}
	out := make([]ObjectInfo, 0)
	for {
		pageSize := 1000
		if limit > 0 && limit-len(out) < pageSize {
			pageSize = limit - len(out)
		}
		items, next, err := s.client.ListObjectInfosAfter(ctx, s.client.Bucket(), prefix, cursor, pageSize)
		if err != nil {
			return nil, "", err
		}
		for _, item := range items {
			out = append(out, fromS3ObjectInfo(item))
		}
		if next == "" || (limit > 0 && len(out) >= limit) {
			return out, next, nil
		}
		cursor = next
	}
}
func (s *S3) Probe(ctx context.Context) error { return s.client.HeadBucket(ctx, s.client.Bucket()) }
func (s *S3) DirectURL(ctx context.Context, key string, ttl, window time.Duration) (string, time.Time, error) {
	if err := ValidateKey(key); err != nil {
		return "", time.Time{}, err
	}
	return s.client.PresignGetURLAt(ctx, s.client.Bucket(), key, time.Now(), ttl, window)
}
func (s *S3) ServerURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	return s.client.ServerGetURL(ctx, s.client.Bucket(), key, ttl)
}
func (s *S3) ObjectAvailable(ctx context.Context, key string) (bool, error) {
	return s.client.ObjectAvailable(ctx, s.client.Bucket(), key)
}
func (s *S3) BeginMutationFence(ctx context.Context) (func(), error) {
	return s.client.BeginMutationFence(ctx)
}

// Identity covers the endpoint, bucket, and key prefix. Bucket names and the
// endpoint's scheme and host are case-insensitive; an endpoint path (a
// gateway tenant, for example) and the key prefix address case-sensitive
// storage and are kept as configured, the prefix normalized exactly as the
// client applies it.
func (s *S3) Identity() string {
	return S3Identity(s.client.Endpoint(), s.client.Bucket(), s.client.KeyPrefix())
}

// S3Identity is the Identity an S3 store opened on endpoint, bucket, and key
// prefix would report, for callers that compare configured settings with a
// recorded identity without opening a client. keyPrefix must already be in
// s3client.NormalizeKeyPrefix form, as the client stores it: normalizing it
// again would trim a prefix such as " cache" and change a recorded identity.
func S3Identity(endpoint, bucket, keyPrefix string) string {
	return BackendS3 + "|" + normalizeEndpoint(endpoint) + "|" + strings.ToLower(strings.TrimSpace(bucket)) + "|" + keyPrefix
}

// normalizeEndpoint lowercases only the case-insensitive parts of an endpoint
// URL. An endpoint that does not parse is lowercased whole, as before.
// NormalizeEndpoint is the endpoint form Identity uses, for callers comparing
// configured endpoints the way the store will.
func NormalizeEndpoint(raw string) string { return normalizeEndpoint(raw) }

func normalizeEndpoint(raw string) string {
	raw = strings.TrimSpace(raw)
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return strings.ToLower(raw)
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	return parsed.String()
}

var _ Store = (*S3)(nil)
var _ DirectURLer = (*S3)(nil)
var _ ConditionalGetter = (*S3)(nil)

func fromS3ObjectInfo(info s3client.ObjectInfo) ObjectInfo {
	out := ObjectInfo{Key: info.Key, Size: info.SizeBytes, ETag: info.ETag}
	if info.LastModified != nil {
		out.ModTime = *info.LastModified
	}
	return out
}
