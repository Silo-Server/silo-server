package diagnostics

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/diagnostics/contract"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func TestServiceIngestRejectsBeforeReserving(t *testing.T) {
	for _, tc := range []struct {
		name          string
		serverID      string
		noticeVersion int
		want          error
	}{
		{"destination mismatch", "other-server", DefaultConsentNoticeVer, ErrDestinationMismatch},
		{"stale consent", "server-1", DefaultConsentNoticeVer + 1, ErrStaleConsent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bundle, info := testDiagnosticsBundle(t)
			repo, store, svc := newIngestFixture()

			manifest := testManifestJSON(t, tc.serverID, tc.noticeVersion, info)
			_, err := svc.Ingest(context.Background(), 42, nil, manifest, bytes.NewReader(bundle))
			if !errors.Is(err, tc.want) {
				t.Fatalf("Ingest error = %v, want %v", err, tc.want)
			}
			if repo.insertCalls != 0 {
				t.Fatalf("InsertReceiving calls = %d, want 0", repo.insertCalls)
			}
			if len(store.puts) != 0 {
				t.Fatalf("PutStream calls = %d, want 0", len(store.puts))
			}
		})
	}
}

func TestServiceIngestArchiveMismatchCompensates(t *testing.T) {
	bundle, info := testDiagnosticsBundle(t)
	info.SHA256 = strings.Repeat("0", 64)
	repo, store, svc := newIngestFixture()

	manifest := testManifestJSON(t, "server-1", DefaultConsentNoticeVer, info)
	_, err := svc.Ingest(context.Background(), 42, nil, manifest, bytes.NewReader(bundle))
	if !errors.Is(err, ErrArchiveMismatch) {
		t.Fatalf("Ingest error = %v, want ErrArchiveMismatch", err)
	}
	if repo.insertCalls != 1 {
		t.Fatalf("InsertReceiving calls = %d, want 1", repo.insertCalls)
	}
	if len(store.puts) != 1 {
		t.Fatalf("PutStream calls = %d, want 1", len(store.puts))
	}
	wantKey := "diagnostics/42/11111111-1111-1111-1111-111111111111.tar.gz"
	if len(store.deleted) != 1 || store.deleted[0] != wantKey {
		t.Fatalf("deleted keys = %v, want [%s]", store.deleted, wantKey)
	}
	if len(repo.failed) != 1 || repo.failed[0] != "11111111-1111-1111-1111-111111111111" {
		t.Fatalf("failed reports = %v, want reserved report id", repo.failed)
	}
	if len(repo.ready) != 0 {
		t.Fatalf("ready reports = %v, want none", repo.ready)
	}
}

func TestServiceIngestProfileAttribution(t *testing.T) {
	lookupErr := errors.New("profile lookup failed")
	lookup := func(_ context.Context, userID int, profileID string) (*userstore.Profile, error) {
		if userID != 42 {
			return nil, nil
		}
		switch profileID {
		case "prof_child":
			return &userstore.Profile{ID: profileID, IsChild: true}, nil
		case "prof_1":
			return &userstore.Profile{ID: profileID}, nil
		case "lookup_error":
			return nil, lookupErr
		}
		return nil, nil
	}
	for _, tc := range []struct {
		name            string
		manifestProfile string
		header          string // empty: no X-Profile-Id
		wantErr         error
		wantProfile     string
	}{
		{name: "unattributed"},
		{name: "child on this account", header: "prof_child", wantProfile: "prof_child"},
		{name: "matching header and manifest", manifestProfile: "prof_1", header: "prof_1", wantProfile: "prof_1"},
		// Another account's profile, or one deleted since capture: stored unattributed.
		{name: "unknown header profile", header: "prof_other"},
		{name: "unknown manifest profile", manifestProfile: "prof_other"},
		{name: "mismatched header and manifest", manifestProfile: "prof_child", header: "prof_1", wantErr: ErrProfileMismatch},
		{name: "lookup error", header: "lookup_error", wantErr: lookupErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bundle, manifest, _ := testDiagnosticsUpload(t, "server-1", DefaultConsentNoticeVer, tc.manifestProfile)
			repo, store, svc := newIngestFixture()
			svc.SetProfileLookup(lookup)
			var header *string
			if tc.header != "" {
				header = &tc.header
			}

			_, err := svc.Ingest(context.Background(), 42, header, manifest, bytes.NewReader(bundle))
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Ingest error = %v, want %v", err, tc.wantErr)
				}
				if len(repo.ready) != 0 || len(store.puts) != 0 {
					t.Fatalf("no report should be stored: ready=%v puts=%v", repo.ready, store.puts)
				}
			} else if err != nil {
				t.Fatalf("Ingest: %v", err)
			}
			got := repo.insertInput.ProfileID
			if tc.wantProfile == "" {
				if got != nil {
					t.Fatalf("ProfileID = %v, want no attribution", *got)
				}
			} else if got == nil || *got != tc.wantProfile {
				t.Fatalf("ProfileID = %v, want %s", got, tc.wantProfile)
			}
		})
	}
}

// newIngestFixture returns a service over empty fakes with a private bucket.
func newIngestFixture() (*fakeDiagnosticReportStore, *fakeDiagnosticObjectStore, *Service) {
	repo := &fakeDiagnosticReportStore{}
	store := &fakeDiagnosticObjectStore{bucket: "private"}
	return repo, store, newTestDiagnosticsService(repo, store)
}

func newTestDiagnosticsService(repo ReportStore, store ObjectStore) *Service {
	settings := newMemorySettingsStore(map[string]string{
		KeyUploadsEnabled:       "true",
		KeyMaxBundleBytes:       "10485760",
		KeyMaxUncompressedBytes: "67108864",
		KeyMaxReportsPerUserDay: "20",
		KeyRetentionDays:        "30",
		KeyMaxBytesPerUser:      "209715200",
		KeyConsentNoticeVersion: "1",
		KeyServerInstanceID:     "server-1",
	})
	svc := NewService(repo, settings, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	svc.SetProfileLookup(func(_ context.Context, _ int, id string) (*userstore.Profile, error) {
		return &userstore.Profile{ID: id}, nil
	})
	svc.now = func() time.Time { return time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC) }
	return svc
}

func testDiagnosticsBundle(t *testing.T) ([]byte, BundleInfo) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	payload := []byte(`{}`)
	if err := tw.WriteHeader(&tar.Header{
		Name: "manifest.json",
		Mode: 0o600,
		Size: int64(len(payload)),
	}); err != nil {
		t.Fatalf("write tar header: %v", err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatalf("write tar payload: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	data := buf.Bytes()
	info, err := ValidateBundle(bytes.NewReader(data), BundleLimits{})
	if err != nil {
		t.Fatalf("ValidateBundle: %v", err)
	}
	return data, info
}

func testManifestJSON(t *testing.T, serverID string, noticeVersion int, archive BundleInfo) []byte {
	t.Helper()
	return testManifestJSONWithProfile(t, serverID, noticeVersion, archive, "prof_1")
}

func testManifestJSONWithProfile(t *testing.T, serverID string, noticeVersion int, archive BundleInfo, profileID string) []byte {
	t.Helper()
	data := diagnosticsManifestBody(serverID, noticeVersion, profileID, "15", &archive)
	if _, err := contract.ValidateManifest(data); err != nil {
		t.Fatalf("test manifest invalid: %v\n%s", err, string(data))
	}
	return data
}

// diagnosticsManifestBody builds a manifest JSON body. When info is nil the
// `archive` object is omitted, producing the embedded manifest.json contract
// form (part-1 manifest minus `archive`).
func diagnosticsManifestBody(serverID string, noticeVersion int, profileID, osVersion string, info *BundleInfo) []byte {
	profileField := ""
	if profileID != "" {
		profileField = `,
			"profile_id": "` + profileID + `"`
	}
	archiveField := ""
	if info != nil {
		archiveField = `,
		"archive": {
			"entries": ["manifest.json"],
			"bytes": ` + strconv.FormatInt(info.CompressedBytes, 10) + `,
			"uncompressed_bytes": ` + strconv.FormatInt(info.UncompressedBytes, 10) + `,
			"sha256": "` + info.SHA256 + `"
		}`
	}
	return []byte(`{
		"schema_version": 1,
		"report": {
			"type": "manual",
			"captured_at": "2026-07-20T12:00:00Z",
			"capture_session_id": "run_test",
			"app_version": "1.0.0",
			"app_build": "100",
			"platform": "android",
			"os_version": "` + osVersion + `"` + profileField + `
		},
		"destination": { "server_instance_id": "` + serverID + `" },
		"consent": { "mode": "manual", "notice_version": ` + strconv.Itoa(noticeVersion) + ` },
		"device_summary": {
			"manufacturer": "Google",
			"model": "Pixel",
			"os": "15",
			"form_factor": "phone"
		},
		"playback_session_ids": ["ps_1"],
		"log_summary": {
			"lines": 1,
			"bytes_gz": 1,
			"dropped_lines": 0,
			"categories": ["crash"],
			"debug_logging": true
		}` + archiveField + `
	}`)
}

// testDiagnosticsUpload builds a coordinated (bundle, manifest) pair: the tar's
// embedded manifest.json is the part-1 manifest minus `archive`, and the part-1
// manifest's archive fields match the built bundle — the shape Ingest accepts.
func testDiagnosticsUpload(t *testing.T, serverID string, noticeVersion int, profileID string) ([]byte, []byte, BundleInfo) {
	t.Helper()
	embedded := diagnosticsManifestBody(serverID, noticeVersion, profileID, "15", nil)
	bundle := buildManifestBundle(t, embedded)
	info, err := ValidateBundle(bytes.NewReader(bundle), BundleLimits{})
	if err != nil {
		t.Fatalf("ValidateBundle: %v", err)
	}
	manifest := diagnosticsManifestBody(serverID, noticeVersion, profileID, "15", &info)
	if _, err := contract.ValidateManifest(manifest); err != nil {
		t.Fatalf("test manifest invalid: %v\n%s", err, manifest)
	}
	return bundle, manifest, info
}

func buildManifestBundle(t *testing.T, manifestBody []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Name: "manifest.json",
		Mode: 0o600,
		Size: int64(len(manifestBody)),
	}); err != nil {
		t.Fatalf("write tar header: %v", err)
	}
	if _, err := tw.Write(manifestBody); err != nil {
		t.Fatalf("write tar payload: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

type fakeDiagnosticReportStore struct {
	insertCalls       int
	insertInput       InsertReceivingInput
	insertErr         error
	ready             []string
	readyBlobs        []BlobInfo
	failed            []string
	markFailedCtxErrs []error
	getReport         *Report
	getErr            error
	deleteReport      *Report
	deleteErr         error
	deleted           []string
}

func (f *fakeDiagnosticReportStore) InsertReceiving(_ context.Context, input InsertReceivingInput) (InsertReceivingResult, error) {
	f.insertCalls++
	f.insertInput = input
	if f.insertErr != nil {
		return InsertReceivingResult{}, f.insertErr
	}
	return InsertReceivingResult{
		ID:      "11111111-1111-1111-1111-111111111111",
		ShortID: "SILO-ABCDEF123456",
	}, nil
}

func (f *fakeDiagnosticReportStore) MarkReady(_ context.Context, id string, blob BlobInfo) error {
	f.ready = append(f.ready, id)
	f.readyBlobs = append(f.readyBlobs, blob)
	return nil
}

func (f *fakeDiagnosticReportStore) MarkFailed(ctx context.Context, id string) error {
	f.failed = append(f.failed, id)
	f.markFailedCtxErrs = append(f.markFailedCtxErrs, ctx.Err())
	return nil
}

func (f *fakeDiagnosticReportStore) GetByID(context.Context, string) (*Report, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	if f.getReport != nil {
		report := *f.getReport
		return &report, nil
	}
	return nil, ErrNotFound
}

func (f *fakeDiagnosticReportStore) ListForAdmin(context.Context, ListFilters) (ListResult, error) {
	return ListResult{}, nil
}

func (f *fakeDiagnosticReportStore) DeleteByID(_ context.Context, id string) (*Report, error) {
	f.deleted = append(f.deleted, id)
	if f.deleteErr != nil {
		return nil, f.deleteErr
	}
	if f.deleteReport != nil {
		report := *f.deleteReport
		return &report, nil
	}
	return nil, ErrNotFound
}

func (f *fakeDiagnosticReportStore) RetentionCandidates(context.Context, time.Time, int64) ([]Report, error) {
	return nil, nil
}

func (f *fakeDiagnosticReportStore) StaleReceiving(context.Context, time.Duration) ([]Report, error) {
	return nil, nil
}

type fakeDiagnosticObjectStore struct {
	bucket        string
	puts          []string
	deleted       []string
	deleteCtxErrs []error
	deleteErr     error
	data          []byte
	putErr        error
	putReadBytes  int64
}

func (f *fakeDiagnosticObjectStore) PutStream(_ context.Context, _ string, key string, r io.Reader, _ string) error {
	if f.putErr != nil {
		if f.putReadBytes > 0 {
			_, _ = io.CopyN(io.Discard, r, f.putReadBytes)
		}
		f.puts = append(f.puts, key)
		return f.putErr
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	f.puts = append(f.puts, key)
	f.data = append(f.data[:0], data...)
	return nil
}

func (f *fakeDiagnosticObjectStore) GetObject(context.Context, string, string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(f.data)), nil
}

func (f *fakeDiagnosticObjectStore) DeleteObject(ctx context.Context, _ string, key string) error {
	f.deleted = append(f.deleted, key)
	f.deleteCtxErrs = append(f.deleteCtxErrs, ctx.Err())
	return f.deleteErr
}

func (f *fakeDiagnosticObjectStore) ListObjects(context.Context, string) ([]string, error) {
	return nil, nil
}

func (f *fakeDiagnosticObjectStore) PresignGetURL(context.Context, string, string, time.Duration) (string, error) {
	return "", nil
}

func (f *fakeDiagnosticObjectStore) Bucket() string {
	return f.bucket
}
