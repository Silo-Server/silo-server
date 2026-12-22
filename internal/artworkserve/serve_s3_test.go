package artworkserve

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
	"github.com/Silo-Server/silo-server/internal/s3client"
	"github.com/Silo-Server/silo-server/internal/s3client/s3test"
)

type s3ArtworkFixture struct {
	srv     *s3test.Server
	store   blobstore.Store
	key     string
	payload []byte
}

func newS3ArtworkFixture(t *testing.T) s3ArtworkFixture {
	t.Helper()
	srv := s3test.New(t, "artwork")
	client := s3client.NewClient(s3client.BucketConfig{
		Endpoint: srv.URL, Bucket: "artwork", AccessKey: "test", SecretKey: "test", PathStyle: true,
	})
	// Wrap through WithMutationFence to verify wrapper chains preserve ConditionalGetter.
	store := blobstore.WithMutationFence(blobstore.NewS3(client))
	key := "tmdb/movies/550/poster/w500." + hex64 + ".webp"
	payload := make([]byte, 65536)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	if err := store.Put(t.Context(), key, payload); err != nil {
		t.Fatal(err)
	}
	return s3ArtworkFixture{srv: srv, store: store, key: key, payload: payload}
}

func serveReq(store blobstore.Store, repair Repairer, key, method string, headers map[string]string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, "/", nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	Serve(rec, req, store, repair, key, func() string { return "public, max-age=2592000, immutable" }, Errors{
		NotFound: func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "not found", http.StatusNotFound) },
		Unavailable: func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		},
	})
	return rec
}

func requireS3Counts(t *testing.T, srv *s3test.Server, label string, wantBytes, wantGets, wantHeads int64) {
	t.Helper()
	if srv.BodyBytesSent() != wantBytes || srv.GetRequests() != wantGets || srv.HeadRequests() != wantHeads {
		t.Fatalf("%s S3 traffic: bytes=%d gets=%d heads=%d, want %d/%d/%d",
			label, srv.BodyBytesSent(), srv.GetRequests(), srv.HeadRequests(), wantBytes, wantGets, wantHeads)
	}
}

func TestServeS3HeadAndConditional304AvoidBodyEgress(t *testing.T) {
	f := newS3ArtworkFixture(t)

	// Full GET baseline.
	f.srv.ResetCounters()
	full := serveReq(f.store, nil, f.key, http.MethodGet, nil)
	if full.Code != http.StatusOK || !bytes.Equal(full.Body.Bytes(), f.payload) {
		t.Fatalf("full GET: status=%d len=%d", full.Code, full.Body.Len())
	}
	etag := full.Header().Get("ETag")
	lastMod := full.Header().Get("Last-Modified")
	requireS3Counts(t, f.srv, "full GET", int64(len(f.payload)), 1, 0)

	// HEAD uses S3 HeadObject: 0 S3 GETs, 1 S3 HEAD, 0 body bytes.
	f.srv.ResetCounters()
	head := serveReq(f.store, nil, f.key, http.MethodHead, nil)
	if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Length") != strconv.Itoa(len(f.payload)) || head.Header().Get("ETag") != etag {
		t.Fatalf("HEAD: status=%d len=%d headers=%v", head.Code, head.Body.Len(), head.Header())
	}
	requireS3Counts(t, f.srv, "HEAD", 0, 0, 1)

	// Strong If-None-Match: 1 conditional S3 GET -> 304, 0 body bytes.
	f.srv.ResetCounters()
	notMod := serveReq(f.store, nil, f.key, http.MethodGet, map[string]string{"If-None-Match": etag})
	if notMod.Code != http.StatusNotModified || notMod.Body.Len() != 0 || notMod.Header().Get("ETag") != etag || notMod.Header().Get("Cache-Control") != "public, max-age=2592000, immutable" {
		t.Fatalf("strong 304: status=%d len=%d headers=%v", notMod.Code, notMod.Body.Len(), notMod.Header())
	}
	requireS3Counts(t, f.srv, "strong 304", 0, 1, 0)

	// Weak/multi-ETag list: HeadObject -> 304, 0 GETs, 0 body bytes.
	f.srv.ResetCounters()
	weak := serveReq(f.store, nil, f.key, http.MethodGet, map[string]string{"If-None-Match": `"other", W/` + etag})
	if weak.Code != http.StatusNotModified || weak.Body.Len() != 0 || weak.Header().Get("ETag") != etag {
		t.Fatalf("weak/list 304: status=%d len=%d headers=%v", weak.Code, weak.Body.Len(), weak.Header())
	}
	requireS3Counts(t, f.srv, "weak/list 304", 0, 0, 1)

	// If-Modified-Since >= Last-Modified: 304, 0 body bytes.
	f.srv.ResetCounters()
	imsTime, err := http.ParseTime(lastMod)
	if err != nil {
		t.Fatal(err)
	}
	ims := serveReq(f.store, nil, f.key, http.MethodGet, map[string]string{"If-Modified-Since": imsTime.Add(time.Second).UTC().Format(http.TimeFormat)})
	if ims.Code != http.StatusNotModified || ims.Body.Len() != 0 {
		t.Fatalf("If-Modified-Since 304: status=%d len=%d", ims.Code, ims.Body.Len())
	}
	requireS3Counts(t, f.srv, "If-Modified-Since 304", 0, 1, 0)

	// Multi-header If-None-Match (RFC 9110 §5.3): must inspect every header line,
	// not forward only the first line to S3.
	f.srv.ResetCounters()
	multiRec := httptest.NewRecorder()
	multiReq := httptest.NewRequest(http.MethodGet, "/", nil)
	multiReq.Header.Add("If-None-Match", `"stale-first-line"`)
	multiReq.Header.Add("If-None-Match", etag)
	Serve(multiRec, multiReq, f.store, nil, f.key, func() string { return "public, max-age=2592000, immutable" }, Errors{
		NotFound: func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "not found", http.StatusNotFound) },
		Unavailable: func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		},
	})
	if multiRec.Code != http.StatusNotModified || multiRec.Body.Len() != 0 || multiRec.Header().Get("ETag") != etag {
		t.Fatalf("multi-header If-None-Match 304: status=%d len=%d headers=%v", multiRec.Code, multiRec.Body.Len(), multiRec.Header())
	}
	requireS3Counts(t, f.srv, "multi-header 304", 0, 0, 1)
}

type unknownLengthPartialStore struct {
	*blobstoretest.Memory
	body         []byte
	contentRange string
}

func (s *unknownLengthPartialStore) GetWith(_ context.Context, key string, _ blobstore.GetOptions) (io.ReadCloser, blobstore.GetResult, error) {
	return io.NopCloser(bytes.NewReader(s.body)), blobstore.GetResult{
		Info:         blobstore.ObjectInfo{Key: key, Size: 100, ETag: `"u1"`},
		Partial:      true,
		ContentRange: s.contentRange,
		RangeLength:  -1,
	}, nil
}

func TestServePartialResponseOmitsUnknownContentLength(t *testing.T) {
	store := &unknownLengthPartialStore{
		Memory:       blobstoretest.New(),
		body:         []byte("partial-slice"),
		contentRange: "bytes 0-12/100",
	}
	key := "tmdb/movies/550/poster/w500." + hex64 + ".webp"
	rec := serveReq(store, nil, key, http.MethodGet, map[string]string{"Range": "bytes=0-12"})
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "partial-slice" {
		t.Fatalf("partial unknown-length: status=%d body=%q", rec.Code, rec.Body.String())
	}
	if cl := rec.Header().Get("Content-Length"); cl != "" {
		t.Fatalf("expected omitted Content-Length for unknown range length, got %q", cl)
	}
}

func TestServeS3RangesForwardToS3WithoutDiscardingPrefix(t *testing.T) {
	f := newS3ArtworkFixture(t)

	// Single range near end: pulls only 512 bytes from S3 (not 60512 or 65536).
	f.srv.ResetCounters()
	partial := serveReq(f.store, nil, f.key, http.MethodGet, map[string]string{"Range": "bytes=60000-60511"})
	if partial.Code != http.StatusPartialContent || !bytes.Equal(partial.Body.Bytes(), f.payload[60000:60512]) {
		t.Fatalf("Range 206: status=%d len=%d", partial.Code, partial.Body.Len())
	}
	if partial.Header().Get("Content-Range") != "bytes 60000-60511/65536" || partial.Header().Get("Content-Length") != "512" {
		t.Fatalf("Range 206 headers=%v", partial.Header())
	}
	requireS3Counts(t, f.srv, "Range 206", 512, 1, 0)

	// Suffix range: pulls only last 100 bytes from S3.
	f.srv.ResetCounters()
	suffix := serveReq(f.store, nil, f.key, http.MethodGet, map[string]string{"Range": "bytes=-100"})
	if suffix.Code != http.StatusPartialContent || !bytes.Equal(suffix.Body.Bytes(), f.payload[len(f.payload)-100:]) {
		t.Fatalf("Suffix Range 206: status=%d len=%d", suffix.Code, suffix.Body.Len())
	}
	requireS3Counts(t, f.srv, "Suffix Range 206", 100, 1, 0)

	// Unsatisfiable and invalid descending ranges: 416 with 0 S3 body bytes.
	for _, rng := range []string{"bytes=99999-100000", "bytes=500-100", "bytes=-0"} {
		f.srv.ResetCounters()
		bad := serveReq(f.store, nil, f.key, http.MethodGet, map[string]string{"Range": rng})
		if bad.Code != http.StatusRequestedRangeNotSatisfiable || bad.Header().Get("Content-Range") != "bytes */65536" {
			t.Fatalf("Range %q: status=%d headers=%v", rng, bad.Code, bad.Header())
		}
		if f.srv.BodyBytesSent() != 0 {
			t.Fatalf("Range %q transferred %d S3 body bytes, want 0", rng, f.srv.BodyBytesSent())
		}
	}

	// Multi-range falls back to full 200 without breaking forward-only contract.
	f.srv.ResetCounters()
	multi := serveReq(f.store, nil, f.key, http.MethodGet, map[string]string{"Range": "bytes=0-9,20-29"})
	if multi.Code != http.StatusOK || !bytes.Equal(multi.Body.Bytes(), f.payload) {
		t.Fatalf("multi-range: status=%d len=%d", multi.Code, multi.Body.Len())
	}
}

func TestServeS3MissingHeadQueuesRepairWithoutGetObject(t *testing.T) {
	f := newS3ArtworkFixture(t)
	f.srv.ResetCounters()
	repair := &repairRecorder{}
	missingKey := "tmdb/movies/999/poster/w500." + hex64 + ".webp"
	miss := serveReq(f.store, repair, missingKey, http.MethodHead, nil)
	if miss.Code != http.StatusNotFound || len(repair.paths) != 1 || repair.paths[0] != "tmdb/movies/999/poster/original."+hex64+".webp" {
		t.Fatalf("missing HEAD: status=%d repairs=%v", miss.Code, repair.paths)
	}
	requireS3Counts(t, f.srv, "missing HEAD", 0, 0, 1)
}

// replacedAfterStat replaces the object once Serve has stat'ed it, so the
// read that follows returns a different object.
type replacedAfterStat struct {
	blobstore.Store
	replace func()
}

func (s replacedAfterStat) Stat(ctx context.Context, key string) (blobstore.ObjectInfo, error) {
	info, err := s.Store.Stat(ctx, key)
	s.replace()
	return info, err
}

func (s replacedAfterStat) GetWith(ctx context.Context, key string, opts blobstore.GetOptions) (io.ReadCloser, blobstore.GetResult, error) {
	return blobstore.GetWith(ctx, s.Store, key, opts)
}

// A weak or listed If-None-Match is checked against a Stat, and the ranged
// read after it can return a newer object. The answer must follow the object
// the read returned: If-None-Match outranks Range, so a match is a 304, not a
// 206 of the new bytes or a 416 from a shorter object.
func TestServeS3ListedIfNoneMatchFollowsTheObjectARangedReadReturned(t *testing.T) {
	for name, tc := range map[string]struct {
		size int
		rng  string
	}{
		"same length, ranged read answers 206": {size: 65536, rng: "bytes=0-9"},
		"shorter, ranged read answers 416":     {size: 100, rng: "bytes=60000-60511"},
		"shorter, suffix range of zero bytes":  {size: 100, rng: "bytes=-0"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newS3ArtworkFixture(t)
			replacement := bytes.Repeat([]byte("B"), tc.size)
			f.srv.Put("artwork", f.key, replacement)
			newETag := serveReq(f.store, nil, f.key, http.MethodHead, nil).Header().Get("ETag")
			f.srv.Put("artwork", f.key, f.payload)

			store := replacedAfterStat{Store: f.store, replace: func() { f.srv.Put("artwork", f.key, replacement) }}
			rec := serveReq(store, nil, f.key, http.MethodGet, map[string]string{
				"If-None-Match": `"stale", W/` + newETag,
				"Range":         tc.rng,
			})
			if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 || rec.Header().Get("ETag") != newETag {
				t.Fatalf("status=%d len=%d headers=%v, want 304 with the replacement's ETag", rec.Code, rec.Body.Len(), rec.Header())
			}
		})
	}
}

// A store that answers a forwarded precondition with a status the code does
// not map (here a non-compliant 412) gets one plain read, which ServeContent
// then answers, rather than failing the request.
func TestServeRetriesAPlainReadAfterAnUnmappedConditionalStatus(t *testing.T) {
	payload := []byte("RIFF....WEBPdata")
	var conditional, plain atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"abc"`)
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		if r.Header.Get("If-None-Match") != "" {
			conditional.Add(1)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = io.WriteString(w, `<Error><Code>PreconditionFailed</Code></Error>`)
			return
		}
		plain.Add(1)
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	}))
	t.Cleanup(srv.Close)
	client := s3client.NewClient(s3client.BucketConfig{Endpoint: srv.URL, Bucket: "artwork", AccessKey: "t", SecretKey: "t", PathStyle: true})
	key := "tmdb/movies/550/poster/w500." + hex64 + ".webp"
	rec := serveReq(blobstore.NewS3(client), nil, key, http.MethodGet, map[string]string{"If-None-Match": `"old"`})
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf("status=%d body=%q, want 200 with the object", rec.Code, rec.Body.String())
	}
	if conditional.Load() != 1 || plain.Load() != 1 {
		t.Fatalf("conditional reads=%d plain reads=%d, want 1 and 1", conditional.Load(), plain.Load())
	}
}

// Garage strips the quotes from an If-None-Match tag before comparing, so the
// ordinary tag "*" matches every object there. Silo must not forward it and
// relay that store's 304.
func TestServeDoesNotForwardTheQuotedStarTag(t *testing.T) {
	payload := []byte("RIFF....WEBPdata")
	const etag = `"abc"`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", etag)
		w.Header().Set("Last-Modified", time.Unix(0, 0).UTC().Format(http.TimeFormat))
		for _, tag := range strings.Split(r.Header.Get("If-None-Match"), ",") {
			if tag = strings.Trim(strings.TrimSpace(tag), `"`); tag == "*" || `"`+tag+`"` == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(payload)
		}
	}))
	t.Cleanup(srv.Close)
	client := s3client.NewClient(s3client.BucketConfig{Endpoint: srv.URL, Bucket: "artwork", AccessKey: "t", SecretKey: "t", PathStyle: true})
	key := "tmdb/movies/550/poster/w500." + hex64 + ".webp"
	rec := serveReq(blobstore.NewS3(client), nil, key, http.MethodGet, map[string]string{"If-None-Match": `"*"`})
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf("status=%d body=%q, want 200 with the object", rec.Code, rec.Body.String())
	}
}

// failingConditionalStore fails every conditional read the way an S3 outage
// does once the SDK has spent its retries, and counts plain reads.
type failingConditionalStore struct {
	*blobstoretest.Memory
	plainGets int
}

func (s *failingConditionalStore) GetWith(context.Context, string, blobstore.GetOptions) (io.ReadCloser, blobstore.GetResult, error) {
	return nil, blobstore.GetResult{}, errors.New("s3 GetObject: 503 SlowDown")
}

func (s *failingConditionalStore) Get(ctx context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	s.plainGets++
	return s.Memory.Get(ctx, key)
}

// A conditional read that failed for a reason other than its headers is not
// read again without them: that would double the failing calls in an outage.
func TestServeDoesNotRetryAFailedConditionalRead(t *testing.T) {
	store := &failingConditionalStore{Memory: blobstoretest.New()}
	key := "tmdb/movies/550/poster/w500." + hex64 + ".webp"
	if err := store.Put(t.Context(), key, []byte("RIFF....WEBPdata")); err != nil {
		t.Fatal(err)
	}
	rec := serveReq(store, nil, key, http.MethodGet, map[string]string{"If-None-Match": `"old"`})
	if rec.Code != http.StatusServiceUnavailable || store.plainGets != 0 {
		t.Fatalf("status=%d plain reads=%d, want 503 and none", rec.Code, store.plainGets)
	}
}
