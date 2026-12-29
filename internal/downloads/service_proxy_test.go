package downloads

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

// A bandwidth cap keeps a download on the API server unless the caps are a
// shared budget in Redis that proxies lease their bytes from: without one,
// each proxy would pace by its own copy of the caps, and an account could
// pull its cap through every proxy at once. An uncapped download may always
// go through a proxy.
func TestCappedDownloadsUseProxiesOnlyWithASharedBudget(t *testing.T) {
	user := &models.User{ID: 9, DownloadAllowed: ptrBool(true)}
	file := &models.MediaFile{ID: 4, ContentID: "movie", FilePath: "/media/movie.mkv", Resolution: "1080p"}
	mr := miniredis.RunT(t)
	for _, tc := range []struct {
		name   string
		cfg    config.DownloadConfig
		shared bool
		want   bool
	}{
		{"uncapped", config.DownloadConfig{Enabled: true}, false, true},
		{"server cap without a shared budget", config.DownloadConfig{Enabled: true, ServerBandwidthBPS: 1 << 20}, false, false},
		{"account cap without a shared budget", config.DownloadConfig{Enabled: true, UserBandwidthBPS: 1 << 20}, false, false},
		{"server cap with a shared budget", config.DownloadConfig{Enabled: true, ServerBandwidthBPS: 1 << 20}, true, true},
		{"account cap with a shared budget", config.DownloadConfig{Enabled: true, UserBandwidthBPS: 1 << 20}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bandwidth := NewBandwidthManager(tc.cfg.ServerBandwidthBPS, tc.cfg.UserBandwidthBPS)
			if tc.shared {
				bandwidth = sharedLeaseManager(t, mr, tc.cfg.ServerBandwidthBPS, tc.cfg.UserBandwidthBPS)
			}
			cfg := tc.cfg
			svc := NewService(nil, bandwidth, nil, fakeFileResolver{file: file}, nil, nil, fakeUserRepo{user}, &syncAccess{}, nil, &cfg)
			target, err := svc.ResolveDirectFile(context.Background(), user.ID, file.ID, "", catalog.AccessFilter{})
			if err != nil {
				t.Fatalf("ResolveDirectFile: %v", err)
			}
			if target.ProxyEligible != tc.want {
				t.Fatalf("proxy eligible = %v, want %v", target.ProxyEligible, tc.want)
			}
		})
	}
}
