package apiv2

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/artworkurl"
)

type jobArtifactStub struct {
	calls int
	id    string
	body  *diagnosticTestBody
	err   error
}

func (s *jobArtifactStub) OpenAdminJobArtifact(_ context.Context, id string) (handlers.AdminJobArtifactDownload, error) {
	s.calls++
	s.id = id
	if s.err != nil {
		return handlers.AdminJobArtifactDownload{}, s.err
	}
	return handlers.AdminJobArtifactDownload{Filename: "job.json.gz", Size: new(int64(6)), Body: s.body}, nil
}

func jobArtifactHandler(t *testing.T, stub *jobArtifactStub) (http.Handler, *artworkurl.Signer) {
	t.Helper()
	signer := artworkurl.NewJobArtifactSigner("test-secret", 15*time.Minute)
	deps := requestDeps(fixtureRequests())
	deps.AdminJobArtifacts = stub
	deps.AdminJobArtifactSigner = signer
	return NewHandler(deps), signer
}

// The route replaces a presigned S3 URL, which the browser opens in a new tab
// with no Authorization header. It must therefore serve on the signature alone,
// with no session of any kind.
func TestAdminJobArtifactDownloadServesSignedCapabilityWithoutSession(t *testing.T) {
	stub := &jobArtifactStub{body: &diagnosticTestBody{Reader: strings.NewReader("bundle")}}
	h, signer := jobArtifactHandler(t, stub)
	path, _ := signer.SignFor("job-abc", time.Now(), 15*time.Minute)

	rec := do(t, h, "GET", path, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec.Body.String() != "bundle" || stub.id != "job-abc" {
		t.Fatalf("body=%q id=%q", rec.Body.String(), stub.id)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/gzip" {
		t.Fatalf("content type = %q", got)
	}
	if !strings.Contains(rec.Header().Get("Content-Disposition"), "job.json.gz") {
		t.Fatalf("disposition = %q", rec.Header().Get("Content-Disposition"))
	}
	if !stub.body.closed {
		t.Fatal("body not closed")
	}
}

// Every rejection is a 404 so the route never tells an unauthorized caller
// whether a job exists, and none of them reaches storage.
func TestAdminJobArtifactDownloadRejectsBadCapabilities(t *testing.T) {
	stub := &jobArtifactStub{body: &diagnosticTestBody{Reader: strings.NewReader("bundle")}}
	h, signer := jobArtifactHandler(t, stub)
	valid, _ := signer.SignFor("job-abc", time.Now(), 15*time.Minute)
	_, query, _ := strings.Cut(valid, "?")

	expired := artworkurl.NewJobArtifactSigner("test-secret", time.Minute)
	expiredPath, _ := expired.SignFor("job-abc", time.Now().Add(-48*time.Hour), time.Minute)

	// An artwork capability for the same key must not open an artifact.
	artworkSigned, _ := artworkurl.NewSigner("test-secret", 15*time.Minute).SignFor("job-abc", time.Now(), 15*time.Minute)
	_, artworkQuery, _ := strings.Cut(artworkSigned, "?")

	for name, path := range map[string]string{
		"no capability":     Prefix + "/admin/jobs/job-abc/artifact",
		"missing signature": Prefix + "/admin/jobs/job-abc/artifact?exp=99999999999",
		"bad expiry":        Prefix + "/admin/jobs/job-abc/artifact?exp=soon&sig=x",
		"tampered":          Prefix + "/admin/jobs/job-abc/artifact?" + strings.Replace(query, "sig=", "sig=x", 1),
		"another job":       Prefix + "/admin/jobs/job-xyz/artifact?" + query,
		"expired":           expiredPath,
		"artwork domain":    Prefix + "/admin/jobs/job-abc/artifact?" + artworkQuery,
	} {
		t.Run(name, func(t *testing.T) {
			rec := do(t, h, "GET", path, "", nil)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
		})
	}
	if stub.calls != 0 {
		t.Fatalf("storage reached %d times by unauthorized callers", stub.calls)
	}
}
