package apiv2

import (
	"context"
	"io"

	"github.com/Silo-Server/silo-server/internal/diagnostics"
)

type ingressFixture struct {
	status diagnostics.Status
}

func (f *ingressFixture) Status(context.Context, int) (diagnostics.Status, error) {
	return f.status, nil
}
func (f *ingressFixture) Ingest(ctx context.Context, user int, profile *string, manifest []byte, bundle io.Reader) (diagnostics.IngestResult, error) {
	panic("unused")
}
func availableIngress() *ingressFixture {
	return &ingressFixture{status: diagnostics.Status{Status: diagnostics.StatusAvailable, ServerInstanceID: "synthetic-instance", AcceptedSchemaVersions: []int{1}, MaxBundleBytes: diagnostics.DefaultMaxBundleBytes, MaxManifestBytes: diagnostics.MaxManifestBytes, UploadChunkBytes: diagnostics.UploadChunkBytes}}
}

type ingressUnreadBody struct{ read bool }

func (b *ingressUnreadBody) Read([]byte) (int, error) { panic("unused") }
