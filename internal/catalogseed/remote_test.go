package catalogseed

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/netguard"
)

func TestDownloadRemoteBundleRefusesMetadataAddress(t *testing.T) {
	_, err := DownloadRemoteBundle(context.Background(), "http://169.254.169.254/latest/seed.json.gz")
	if !errors.Is(err, ErrRemoteAddressNotAllowed) || !errors.Is(err, netguard.ErrBlockedDestination) {
		t.Fatalf("metadata address error = %v, want ErrRemoteAddressNotAllowed wrapping ErrBlockedDestination", err)
	}
}
