package watchsync

import (
	"context"
	"errors"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

func TestPluginProviderPersistsRotatedCredentialsOnlyOverTheOnesItUsed(t *testing.T) {
	used := Connection{
		ID: "connection", Provider: testPluginProviderKey, UserID: 1, ProfileID: "profile",
		AccessToken: "old", RefreshToken: "old-refresh",
	}
	rotated := &pluginv1.WatchSyncCredentials{AccessToken: "rotated", RefreshToken: "rotated-refresh"}

	t.Run("unchanged", func(t *testing.T) {
		repo := &fakePluginCredentialRepository{saved: used}
		provider := &PluginProvider{repository: repo}
		conn, err := provider.persistUpdatedCredentials(t.Context(), used, rotated)
		if err != nil || conn.AccessToken != "rotated" || repo.saved.AccessToken != "rotated" {
			t.Fatalf("conn=%+v saved=%+v err=%v", conn, repo.saved, err)
		}
	})
	t.Run("changed meanwhile", func(t *testing.T) {
		reconnected := used
		reconnected.AccessToken, reconnected.RefreshToken = "reconnected", "reconnected-refresh"
		repo := &fakePluginCredentialRepository{saved: reconnected}
		provider := &PluginProvider{repository: repo}
		conn, err := provider.persistUpdatedCredentials(t.Context(), used, rotated)
		if err != nil || conn.AccessToken != "rotated" {
			t.Fatalf("the call should finish with its rotated credentials: conn=%+v err=%v", conn, err)
		}
		if repo.saved.AccessToken != "reconnected" {
			t.Fatalf("stored credentials overwritten: %+v", repo.saved)
		}
	})
	t.Run("rotated again by a later call in the same flow", func(t *testing.T) {
		repo := &fakePluginCredentialRepository{saved: used}
		client := &fakeWatchSyncPluginClient{listResponses: []*pluginv1.WatchSyncListRemoteStateResponse{
			{UpdatedCredentials: rotated},
			{UpdatedCredentials: &pluginv1.WatchSyncCredentials{AccessToken: "rotated-again", RefreshToken: "rotated-again-refresh"}},
		}}
		provider, err := NewPluginProvider(PluginProviderOptions{
			InstallationID: 4, ProviderKey: testPluginProviderKey, CapabilityID: testPluginCapabilityID,
			Descriptor: &pluginv1.WatchSyncProviderDescriptor{
				AuthMethods:   []pluginv1.WatchSyncAuthMethod{pluginv1.WatchSyncAuthMethod_WATCH_SYNC_AUTH_METHOD_API_KEY},
				ImportWatched: true, MaxBatchSize: 25,
			},
			ResolveClient: func(context.Context, int, string) (WatchSyncPluginClient, error) { return client, nil },
			Repository:    repo,
		})
		if err != nil {
			t.Fatal(err)
		}
		// A flow hands both calls the connection it loaded at the start.
		for range 2 {
			if _, err := provider.FetchWatchedBatch(t.Context(), ServerConfig{}, used); err != nil {
				t.Fatal(err)
			}
		}
		if got := client.listRequests[1].GetContext().GetCredentials().GetAccessToken(); got != "rotated" {
			t.Fatalf("second call sent access token %q, want the rotated one", got)
		}
		if repo.saved.AccessToken != "rotated-again" {
			t.Fatalf("stored access token = %q, want the second rotation", repo.saved.AccessToken)
		}
	})
	t.Run("disconnected", func(t *testing.T) {
		repo := &fakePluginCredentialRepository{err: ErrConnectionNotFound}
		provider := &PluginProvider{repository: repo}
		if _, err := provider.persistUpdatedCredentials(t.Context(), used, rotated); !isRetryableProviderError(err) || !errors.Is(err, ErrConnectionNotFound) {
			t.Fatalf("err = %v, want a retryable error", err)
		}
	})
}
