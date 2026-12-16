package s3client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

type conditionalS3Fixture struct {
	client    *Client
	modTime   time.Time
	etag      string
	requests  *atomic.Int32
	bodyBytes *atomic.Int64
	exporter  *tracetest.InMemoryExporter
}

func newConditionalS3Fixture(t *testing.T) conditionalS3Fixture {
	t.Helper()
	payload := []byte("0123456789abcdef")
	modTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	const objectETag = `"etag-v1"`

	var requests atomic.Int32
	var bodyBytes atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("ETag", objectETag)
		w.Header().Set("Last-Modified", modTime.Format(http.TimeFormat))
		if r.Header.Get("If-None-Match") == objectETag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if rawIMS := r.Header.Get("If-Modified-Since"); rawIMS != "" {
			if ims, err := http.ParseTime(rawIMS); err == nil && !modTime.After(ims) {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
		switch r.Header.Get("Range") {
		case "bytes=4-7":
			w.Header().Set("Content-Range", "bytes 4-7/16")
			w.Header().Set("Content-Length", "4")
			w.WriteHeader(http.StatusPartialContent)
			slice := payload[4:8]
			bodyBytes.Add(int64(len(slice)))
			if n, _ := w.Write(slice); n != len(slice) {
				bodyBytes.Add(int64(n - len(slice)))
			}
			return
		case "bytes=99-120":
			w.Header().Set("Content-Range", "bytes */16")
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			_, _ = io.WriteString(w, `<Error><Code>InvalidRange</Code></Error>`)
			return
		}
		w.Header().Set("Content-Length", "16")
		w.WriteHeader(http.StatusOK)
		bodyBytes.Add(int64(len(payload)))
		if n, _ := w.Write(payload); n != len(payload) {
			bodyBytes.Add(int64(n - len(payload)))
		}
	}))
	t.Cleanup(srv.Close)

	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	old := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(old); _ = provider.Shutdown(context.Background()) })

	client := NewClient(BucketConfig{
		Endpoint: srv.URL, Bucket: "artwork", AccessKey: "test", SecretKey: "test", PathStyle: true, Role: "assets",
	})
	return conditionalS3Fixture{
		client: client, modTime: modTime, etag: objectETag,
		requests: &requests, bodyBytes: &bodyBytes, exporter: exporter,
	}
}

func TestGetObjectStreamWithPreconditions(t *testing.T) {
	f := newConditionalS3Fixture(t)

	body, res, err := f.client.GetObjectStreamWith(t.Context(), f.client.Bucket(), "poster.webp", GetOptions{IfNoneMatch: f.etag})
	if !errors.Is(err, ErrNotModified) || body != nil {
		t.Fatalf("matching If-None-Match = (%v, %v), want nil + ErrNotModified", body, err)
	}
	if f.requests.Load() != 1 || f.bodyBytes.Load() != 0 {
		t.Fatalf("304 requests=%d bodyBytes=%d, want 1 and 0", f.requests.Load(), f.bodyBytes.Load())
	}
	if res.Info.ETag != f.etag || res.Info.LastModified == nil || !res.Info.LastModified.Equal(f.modTime) {
		t.Fatalf("304 metadata = %+v", res.Info)
	}
	spans := f.exporter.GetSpans()
	if len(spans) != 1 || spans[0].Status.Code == codes.Error {
		t.Fatalf("304 span should not be marked as error: %+v", spans)
	}

	f.bodyBytes.Store(0)
	if _, _, err := f.client.GetObjectStreamWith(t.Context(), f.client.Bucket(), "poster.webp", GetOptions{IfModifiedSince: f.modTime}); !errors.Is(err, ErrNotModified) {
		t.Fatalf("matching If-Modified-Since err = %v, want ErrNotModified", err)
	}
	if f.bodyBytes.Load() != 0 {
		t.Fatalf("If-Modified-Since 304 transferred %d body bytes, want 0", f.bodyBytes.Load())
	}
}

func TestGetObjectStreamWithRanges(t *testing.T) {
	f := newConditionalS3Fixture(t)

	body, res, err := f.client.GetObjectStreamWith(t.Context(), f.client.Bucket(), "poster.webp", GetOptions{Range: "bytes=4-7"})
	if err != nil {
		t.Fatalf("range err = %v", err)
	}
	got, _ := io.ReadAll(body)
	_ = body.Close()
	if string(got) != "4567" || !res.Partial || res.ContentRange != "bytes 4-7/16" || res.RangeLength != 4 || res.Info.SizeBytes != 16 {
		t.Fatalf("range result = %q %+v", got, res)
	}
	if f.bodyBytes.Load() != 4 {
		t.Fatalf("range transferred %d body bytes, want 4", f.bodyBytes.Load())
	}

	f.bodyBytes.Store(0)
	_, res, err = f.client.GetObjectStreamWith(t.Context(), f.client.Bucket(), "poster.webp", GetOptions{Range: "bytes=99-120"})
	if !errors.Is(err, ErrRangeNotSatisfiable) || res.ContentRange != "bytes */16" || res.Info.SizeBytes != 16 {
		t.Fatalf("416 = (%+v, %v), want ErrRangeNotSatisfiable with bytes */16", res, err)
	}
	if f.bodyBytes.Load() != 0 {
		t.Fatalf("416 transferred %d body bytes, want 0", f.bodyBytes.Load())
	}
	if spans := f.exporter.GetSpans(); len(spans) != 2 || spans[1].Status.Code == codes.Error {
		t.Fatalf("a client's unsatisfiable range should not mark the S3 span as an error: %+v", spans)
	}
}

func TestGetObjectStreamWithChunkedPartialDerivesRangeLength(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, _ := w.(http.Flusher)
		switch r.Header.Get("Range") {
		case "bytes=4-7":
			w.Header().Set("Content-Range", "bytes 4-7/16")
			w.WriteHeader(http.StatusPartialContent)
			if flusher != nil {
				flusher.Flush()
			}
			_, _ = io.WriteString(w, "4567")
		case "bytes=8-11":
			w.Header().Set("Content-Range", "bytes 8-11/*")
			w.Header().Set("Content-Length", "4")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "89ab")
		default:
			w.Header().Set("Content-Range", "bytes unknown")
			w.WriteHeader(http.StatusPartialContent)
			if flusher != nil {
				flusher.Flush()
			}
			_, _ = io.WriteString(w, "4567")
		}
	}))
	t.Cleanup(srv.Close)

	client := NewClient(BucketConfig{
		Endpoint: srv.URL, Bucket: "artwork", AccessKey: "test", SecretKey: "test", PathStyle: true,
	})

	body, res, err := client.GetObjectStreamWith(t.Context(), client.Bucket(), "poster.webp", GetOptions{Range: "bytes=4-7"})
	if err != nil {
		t.Fatalf("chunked 206 err = %v", err)
	}
	got, _ := io.ReadAll(body)
	_ = body.Close()
	if string(got) != "4567" || !res.Partial || res.RangeLength != 4 || res.Info.SizeBytes != 16 {
		t.Fatalf("chunked 206 = %q %+v, want RangeLength=4 SizeBytes=16", got, res)
	}

	body2, res2, err := client.GetObjectStreamWith(t.Context(), client.Bucket(), "poster.webp", GetOptions{Range: "bytes=0-3"})
	if err != nil {
		t.Fatalf("unparseable chunked 206 err = %v", err)
	}
	_, _ = io.Copy(io.Discard, body2)
	_ = body2.Close()
	if !res2.Partial || res2.RangeLength != -1 {
		t.Fatalf("unparseable chunked 206 = %+v, want RangeLength=-1", res2)
	}

	// Content-Length counts the range; an unknown total stays unknown.
	body3, res3, err := client.GetObjectStreamWith(t.Context(), client.Bucket(), "poster.webp", GetOptions{Range: "bytes=8-11"})
	if err != nil {
		t.Fatalf("206 of unknown total err = %v", err)
	}
	_, _ = io.Copy(io.Discard, body3)
	_ = body3.Close()
	if !res3.Partial || res3.RangeLength != 4 || res3.Info.SizeBytes != -1 {
		t.Fatalf("206 of unknown total = %+v, want RangeLength=4 SizeBytes=-1", res3)
	}
}
