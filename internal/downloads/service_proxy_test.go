package downloads

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Proxies pay for download bytes from the cluster budget the core leases
// out, so a bandwidth cap no longer keeps a download on the API server.
func TestCappedDownloadsStayProxyEligible(t *testing.T) {
	user := &models.User{ID: 9, DownloadAllowed: ptrBool(true)}
	file := &models.MediaFile{ID: 4, ContentID: "movie", FilePath: "/media/movie.mkv", Resolution: "1080p"}
	for _, cfg := range []config.DownloadConfig{
		{Enabled: true},
		{Enabled: true, ServerBandwidthBPS: 1 << 20},
		{Enabled: true, UserBandwidthBPS: 1 << 20},
	} {
		svc := NewService(nil, nil, nil, fakeFileResolver{file: file}, nil, nil, fakeUserRepo{user}, &syncAccess{}, nil, &cfg)
		target, err := svc.ResolveDirectFile(context.Background(), user.ID, file.ID, "", catalog.AccessFilter{})
		if err != nil {
			t.Fatalf("ResolveDirectFile(%+v): %v", cfg, err)
		}
		if !target.ProxyEligible {
			t.Fatalf("ResolveDirectFile(%+v) is not proxy eligible", cfg)
		}
	}
}
