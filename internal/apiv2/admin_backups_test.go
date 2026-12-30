package apiv2

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/backup"
	"github.com/Silo-Server/silo-server/internal/models"
)

type fakeBackups struct {
	calls []string
}

func (f *fakeBackups) UploadsAvailable() bool { return true }

func (f *fakeBackups) Uploads(context.Context) ([]backup.UploadSession, error) { panic("unused") }
func (f *fakeBackups) CreateUpload(_ context.Context, _ int, size int64, _ string, _ int64) (backup.UploadSession, error) {
	panic("unused")
}
func (f *fakeBackups) PutUploadPart(_ context.Context, id string, part int, body io.Reader, _ int64) (backup.UploadSession, error) {
	panic("unused")
}
func (f *fakeBackups) CompleteUpload(_ context.Context, id string) (backup.UploadSession, error) {
	panic("unused")
}
func (f *fakeBackups) DeleteUpload(_ context.Context, id string) error { panic("unused") }
func (f *fakeBackups) PreviewUpload(_ context.Context, id string, _ bool) (*backup.RestorePreview, error) {
	panic("unused")
}

func (f *fakeBackups) Configured() bool       { return true }
func (f *fakeBackups) Destinations() []string { panic("unused") }
func (f *fakeBackups) TestS3(_ context.Context, cfg backup.S3Config) (backup.S3TestResult, error) {
	panic("unused")
}
func (f *fakeBackups) AcknowledgeKey(_ context.Context, check string) error { panic("unused") }
func (f *fakeBackups) List(context.Context) (backup.Listing, error)         { panic("unused") }
func (f *fakeBackups) StartManual(context.Context) (string, error)          { panic("unused") }
func (f *fakeBackups) Delete(_ context.Context, id string) error            { panic("unused") }
func (f *fakeBackups) DownloadLinks(_ context.Context, id, scope string, _ time.Duration) ([]backup.ObjectLink, error) {
	f.calls = append(f.calls, "links "+id+" "+scope)
	return []backup.ObjectLink{{Name: backup.DumpName, Size: 4}}, nil
}
func (f *fakeBackups) Preview(_ context.Context, id string, _ bool) (*backup.RestorePreview, error) {
	panic("unused")
}
func (f *fakeBackups) StartRestore(_ context.Context, userID int, req backup.RestoreRequest) (*models.AdminJob, error) {
	panic("unused")
}
func (f *fakeBackups) OpenObject(_ context.Context, id, name string) (io.ReadCloser, int64, error) {
	f.calls = append(f.calls, "open "+id+" "+name)
	return io.NopCloser(strings.NewReader("dump")), 4, nil
}

const (
	testKeyCheck = "1a2b-3c4d-5e6f-7a8b"
	testBackupID = "20261031T040000Z-manual"
	testUploadID = "0f8fad5b-d9cb-469f-a165-70867728950e"
)

func backupsHandler(f *fakeBackups) http.Handler { return backupsHandlerWith(f, nil) }

func backupsHandlerWith(f *fakeBackups, adjust func(*Dependencies)) http.Handler {
	deps := requestDeps(fixtureRequests())
	if adjust != nil {
		adjust(&deps)
	}
	deps.AdminBackups = f
	deps.AdminBackupSigner = artworkurl.NewBackupObjectSigner("test-secret", time.Minute)
	return NewHandler(deps)
}

// TestAdminBackupObjectDownloadNeedsItsCapability: the streaming route takes
// no session, so only a link minted for that object of that backup opens it.
func TestAdminBackupObjectDownloadNeedsItsCapability(t *testing.T) {
	f := &fakeBackups{}
	h := backupsHandler(f)
	rec := do(t, h, http.MethodPost, Prefix+"/admin/backups/"+testBackupID+"/download-links", `{"scope":"full"}`, actingRequestAdmin)
	var links struct {
		Items []AdminBackupDownloadLink `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &links); err != nil || len(links.Items) != 1 {
		t.Fatalf("links = %d %s", rec.Code, rec.Body.String())
	}
	signed := links.Items[0].URL
	u, err := url.Parse(signed)
	if err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	unsigned := Prefix + "/admin/backups/" + testBackupID + "/objects/" + backup.DumpName
	otherObject := Prefix + "/admin/backups/" + testBackupID + "/objects/" + backup.BlobsName + "?" + u.RawQuery
	otherBackup := Prefix + "/admin/backups/20261030T040000Z-manual/objects/" + backup.DumpName + "?" + u.RawQuery
	for _, path := range []string{unsigned, otherObject, otherBackup} {
		requireProblem(t, do(t, h, http.MethodGet, path, "", actingRequestAdmin), TypeNotFound)
	}
	if len(f.calls) != 0 {
		t.Fatalf("a request without its capability opened an object: %v", f.calls)
	}
	ok := do(t, h, http.MethodGet, signed, "", nil)
	if ok.Code != http.StatusOK || ok.Body.String() != "dump" {
		t.Fatalf("signed download = %d %q", ok.Code, ok.Body.String())
	}
}
