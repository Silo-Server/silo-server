package trickplay

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/s3client"
	"github.com/Silo-Server/silo-server/internal/s3client/s3test"
)

type stubManifestRepo struct {
	manifests map[int]Manifest
}

func (r stubManifestRepo) Manifests(_ context.Context, fileIDs []int, _ string) (map[int]Manifest, error) {
	out := make(map[int]Manifest, len(fileIDs))
	for _, id := range fileIDs {
		if m, ok := r.manifests[id]; ok {
			out[id] = m
		}
	}
	return out, nil
}

func (r stubManifestRepo) ProtectRevision(context.Context, int, int64, time.Time, string) (bool, error) {
	return true, nil
}

func newConditionalReaderFixture(t *testing.T) (*s3test.Server, *Reader, []byte) {
	t.Helper()
	srv := s3test.New(t, "artwork")
	client := s3client.NewClient(s3client.BucketConfig{
		Endpoint: srv.URL, Bucket: "artwork", AccessKey: "test", SecretKey: "test", PathStyle: true,
	})
	store := blobstore.NewS3(client)
	manifest := Manifest{
		FileID:         42,
		Revision:       7001,
		Width:          300,
		Height:         168,
		TileColumns:    10,
		TileRows:       8,
		IntervalMS:     10000,
		ThumbnailCount: 80,
		SheetCount:     1,
	}
	sheetBytes := bytes.Repeat([]byte("jpeg-sheet-data-"), 8192) // 128 KiB
	if err := store.Put(t.Context(), manifest.SheetKey(0), sheetBytes); err != nil {
		t.Fatal(err)
	}
	reader := &Reader{
		repo:  stubManifestRepo{manifests: map[int]Manifest{42: manifest}},
		store: store,
	}
	return srv, reader, sheetBytes
}

func TestOpenSheetConditional304SkipsS3(t *testing.T) {
	srv, reader, sheetBytes := newConditionalReaderFixture(t)

	for _, inm := range []string{`"7001-0"`, `W/"7001-0"`, `"1-0", "7001-0"`, `*`} {
		srv.ResetCounters()
		res, ok, err := reader.OpenSheetConditional(t.Context(), 42, 300, 0, SheetOpenOptions{IfNoneMatch: inm})
		if err != nil || !ok || !res.NotModified || res.Body != nil || res.ETag != `"7001-0"` {
			t.Fatalf("If-None-Match %q: ok=%v res=%+v err=%v", inm, ok, res, err)
		}
		if srv.GetRequests() != 0 || srv.HeadRequests() != 0 || srv.BodyBytesSent() != 0 {
			t.Fatalf("If-None-Match %q hit S3: gets=%d heads=%d bytes=%d", inm, srv.GetRequests(), srv.HeadRequests(), srv.BodyBytesSent())
		}
	}

	// Stale If-None-Match fetches full bytes from S3.
	srv.ResetCounters()
	stale, ok, err := reader.OpenSheetConditional(t.Context(), 42, 300, 0, SheetOpenOptions{IfNoneMatch: `"6999-0"`})
	if err != nil || !ok || stale.NotModified || stale.Body == nil {
		t.Fatalf("stale If-None-Match: ok=%v res=%+v err=%v", ok, stale, err)
	}
	_, _ = io.Copy(io.Discard, stale.Body)
	_ = stale.Body.Close()
	if srv.GetRequests() != 1 || srv.BodyBytesSent() != int64(len(sheetBytes)) {
		t.Fatalf("stale If-None-Match S3 traffic: gets=%d bytes=%d", srv.GetRequests(), srv.BodyBytesSent())
	}
}

func TestOpenSheetConditionalGetSizeAndHeadStatsOnly(t *testing.T) {
	srv, reader, sheetBytes := newConditionalReaderFixture(t)

	// Unconditional GET returns exact Size.
	srv.ResetCounters()
	got, ok, err := reader.OpenSheetConditional(t.Context(), 42, 300, 0, SheetOpenOptions{})
	if err != nil || !ok || got.NotModified {
		t.Fatalf("unconditional open: ok=%v notMod=%v err=%v", ok, got.NotModified, err)
	}
	data, _ := io.ReadAll(got.Body)
	_ = got.Body.Close()
	if !bytes.Equal(data, sheetBytes) || got.ETag != `"7001-0"` || !got.HasSize || got.Size != int64(len(sheetBytes)) {
		t.Fatalf("unconditional result: len=%d etag=%q hasSize=%v size=%d", len(data), got.ETag, got.HasSize, got.Size)
	}
	if srv.GetRequests() != 1 || srv.BodyBytesSent() != int64(len(sheetBytes)) {
		t.Fatalf("unconditional S3 traffic: gets=%d bytes=%d", srv.GetRequests(), srv.BodyBytesSent())
	}

	// HEAD (MetadataOnly): 0 S3 GETs, 1 S3 HEAD, 0 body bytes, exact Size.
	srv.ResetCounters()
	head, ok, err := reader.OpenSheetConditional(t.Context(), 42, 300, 0, SheetOpenOptions{MetadataOnly: true})
	if err != nil || !ok || head.NotModified || head.Body != nil || !head.HasSize || head.Size != int64(len(sheetBytes)) {
		t.Fatalf("MetadataOnly: ok=%v res=%+v err=%v", ok, head, err)
	}
	if srv.GetRequests() != 0 || srv.HeadRequests() != 1 || srv.BodyBytesSent() != 0 {
		t.Fatalf("MetadataOnly S3 traffic: gets=%d heads=%d bytes=%d", srv.GetRequests(), srv.HeadRequests(), srv.BodyBytesSent())
	}
}
