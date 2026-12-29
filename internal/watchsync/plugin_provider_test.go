package watchsync

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-server/internal/historyimport"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	testPluginProviderKey  = "plugin:4:anilist"
	testPluginCapabilityID = "anilist"
	testWatchHistoryID     = "history-1"
	testSecondHistoryID    = "history-2"
	testPlaybackSessionID  = "playback-1"
	testEpisodeMediaID     = "episode-1"
)

type fakeWatchSyncPluginClient struct {
	exchangeResponse    *pluginv1.WatchSyncCredentialResponse
	refreshResponse     *pluginv1.WatchSyncCredentialResponse
	accountResponse     *pluginv1.WatchSyncGetAccountResponse
	applyResponse       *pluginv1.WatchSyncApplyEventsResponse
	deviceStartResponse *pluginv1.WatchSyncDeviceAuthorizationServiceStartResponse
	devicePollResponse  *pluginv1.WatchSyncDeviceAuthorizationServicePollResponse
	listResponse        *pluginv1.WatchSyncListRemoteStateResponse
	listResponses       []*pluginv1.WatchSyncListRemoteStateResponse
	applyStatus         pluginv1.WatchSyncApplyStatus // answers every event when applyResponse is nil
	applyFault          *pluginv1.WatchSyncFault      // attached to each applyStatus answer
	applyErr            error
	applyRequest        *pluginv1.WatchSyncApplyEventsRequest
	exchangeRequest     *pluginv1.WatchSyncExchangeAPIKeyRequest
	refreshRequest      *pluginv1.WatchSyncRefreshCredentialsRequest
	accountRequest      *pluginv1.WatchSyncGetAccountRequest
	deviceStartRequest  *pluginv1.WatchSyncDeviceAuthorizationServiceStartRequest
	devicePollRequest   *pluginv1.WatchSyncDeviceAuthorizationServicePollRequest
	listRequests        []*pluginv1.WatchSyncListRemoteStateRequest
	customListsResponse *pluginv1.WatchSyncCustomListServiceListCustomListsResponse
	customItemResponses []*pluginv1.WatchSyncCustomListServiceListCustomListItemsResponse
	customItemRequests  []*pluginv1.WatchSyncCustomListServiceListCustomListItemsRequest
	customErr           error
}

func (f *fakeWatchSyncPluginClient) StartDeviceAuthorization(_ context.Context, req *pluginv1.WatchSyncDeviceAuthorizationServiceStartRequest) (*pluginv1.WatchSyncDeviceAuthorizationServiceStartResponse, error) {
	f.deviceStartRequest = req
	if f.deviceStartResponse != nil {
		return f.deviceStartResponse, nil
	}
	return &pluginv1.WatchSyncDeviceAuthorizationServiceStartResponse{}, nil
}

func (f *fakeWatchSyncPluginClient) PollDeviceAuthorization(_ context.Context, req *pluginv1.WatchSyncDeviceAuthorizationServicePollRequest) (*pluginv1.WatchSyncDeviceAuthorizationServicePollResponse, error) {
	f.devicePollRequest = req
	if f.devicePollResponse != nil {
		return f.devicePollResponse, nil
	}
	return &pluginv1.WatchSyncDeviceAuthorizationServicePollResponse{}, nil
}

func (f *fakeWatchSyncPluginClient) ExchangeAPIKey(_ context.Context, req *pluginv1.WatchSyncExchangeAPIKeyRequest) (*pluginv1.WatchSyncCredentialResponse, error) {
	f.exchangeRequest = req
	return f.exchangeResponse, nil
}
func (f *fakeWatchSyncPluginClient) RefreshCredentials(_ context.Context, req *pluginv1.WatchSyncRefreshCredentialsRequest) (*pluginv1.WatchSyncCredentialResponse, error) {
	f.refreshRequest = req
	if f.refreshResponse != nil {
		return f.refreshResponse, nil
	}
	return &pluginv1.WatchSyncCredentialResponse{}, nil
}
func (f *fakeWatchSyncPluginClient) GetAccount(_ context.Context, req *pluginv1.WatchSyncGetAccountRequest) (*pluginv1.WatchSyncGetAccountResponse, error) {
	f.accountRequest = req
	if f.accountResponse != nil {
		return f.accountResponse, nil
	}
	return &pluginv1.WatchSyncGetAccountResponse{Account: &pluginv1.WatchSyncAccount{ExternalSubject: testProviderAccountID}}, nil
}
func (f *fakeWatchSyncPluginClient) ApplyEvents(_ context.Context, req *pluginv1.WatchSyncApplyEventsRequest) (*pluginv1.WatchSyncApplyEventsResponse, error) {
	f.applyRequest = req
	if f.applyResponse == nil && f.applyStatus != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_UNSPECIFIED {
		response := &pluginv1.WatchSyncApplyEventsResponse{}
		for _, event := range req.GetEvents() {
			response.Results = append(response.Results, &pluginv1.WatchSyncApplyResult{EventId: event.GetEventId(), Status: f.applyStatus, Fault: f.applyFault})
		}
		return response, f.applyErr
	}
	return f.applyResponse, f.applyErr
}

func (f *fakeWatchSyncPluginClient) ListRemoteState(_ context.Context, req *pluginv1.WatchSyncListRemoteStateRequest) (*pluginv1.WatchSyncListRemoteStateResponse, error) {
	f.listRequests = append(f.listRequests, req)
	if len(f.listResponses) > 0 {
		response := f.listResponses[0]
		f.listResponses = f.listResponses[1:]
		return response, nil
	}
	if f.listResponse != nil {
		return f.listResponse, nil
	}
	return &pluginv1.WatchSyncListRemoteStateResponse{}, nil
}

func (f *fakeWatchSyncPluginClient) ListCustomLists(context.Context, *pluginv1.WatchSyncCustomListServiceListCustomListsRequest) (*pluginv1.WatchSyncCustomListServiceListCustomListsResponse, error) {
	if f.customErr != nil {
		return nil, f.customErr
	}
	if f.customListsResponse != nil {
		return f.customListsResponse, nil
	}
	return &pluginv1.WatchSyncCustomListServiceListCustomListsResponse{}, nil
}

func (f *fakeWatchSyncPluginClient) ListCustomListItems(_ context.Context, req *pluginv1.WatchSyncCustomListServiceListCustomListItemsRequest) (*pluginv1.WatchSyncCustomListServiceListCustomListItemsResponse, error) {
	f.customItemRequests = append(f.customItemRequests, req)
	if f.customErr != nil {
		return nil, f.customErr
	}
	if len(f.customItemResponses) > 0 {
		response := f.customItemResponses[0]
		f.customItemResponses = f.customItemResponses[1:]
		return response, nil
	}
	return &pluginv1.WatchSyncCustomListServiceListCustomListItemsResponse{}, nil
}

type fakePluginCredentialRepository struct {
	saved Connection
	err   error
}

func (r *fakePluginCredentialRepository) GetConnectionByID(_ context.Context, id string) (Connection, bool, error) {
	if r.err != nil {
		return Connection{}, false, r.err
	}
	if r.saved.ID != id {
		return Connection{}, false, nil
	}
	return r.saved, true, nil
}

func (r *fakePluginCredentialRepository) UpdateConnectionTokens(_ context.Context, expected, updated Connection) (Connection, error) {
	if r.err != nil {
		return Connection{}, r.err
	}
	if r.saved.ID != expected.ID {
		return Connection{}, ErrConnectionNotFound
	}
	if !connectionCredentialsMatch(r.saved, expected) {
		return Connection{}, ErrStaleConnection
	}
	r.saved = updated
	return updated, nil
}

func testPluginProvider(t *testing.T, client WatchSyncPluginClient) *PluginProvider {
	t.Helper()
	return testPluginProviderWithDescriptor(t, client, &pluginv1.WatchSyncProviderDescriptor{
		AuthMethods:   []pluginv1.WatchSyncAuthMethod{pluginv1.WatchSyncAuthMethod_WATCH_SYNC_AUTH_METHOD_API_KEY},
		ExportWatched: true,
		MaxBatchSize:  25,
	})
}

func testPluginProviderWithDescriptor(t *testing.T, client WatchSyncPluginClient, descriptor *pluginv1.WatchSyncProviderDescriptor) *PluginProvider {
	t.Helper()
	provider, err := NewPluginProvider(PluginProviderOptions{
		InstallationID: 4,
		ProviderKey:    testPluginProviderKey,
		CapabilityID:   testPluginCapabilityID,
		DisplayName:    "AniList",
		Descriptor:     descriptor,
		ResolveClient: func(context.Context, int, string) (WatchSyncPluginClient, error) {
			return client, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return provider
}

func TestPluginProviderRejectsMissingAccountIdentity(t *testing.T) {
	for _, subject := range []string{"", " \t\n "} {
		client := &fakeWatchSyncPluginClient{exchangeResponse: &pluginv1.WatchSyncCredentialResponse{
			Credentials: &pluginv1.WatchSyncCredentials{AccessToken: testValidatedToken, TokenType: testBearerTokenType},
			Account:     &pluginv1.WatchSyncAccount{ExternalSubject: subject, Username: testPluginUsername},
		}}
		provider := testPluginProvider(t, client)
		if _, _, err := provider.ConnectWithAPIKey(context.Background(), "input-token"); err == nil || !strings.Contains(err.Error(), "account identity") {
			t.Fatalf("subject %q: error = %v", subject, err)
		}
	}
}

func TestPluginProviderClassifiesAndRedactsConnectionSecrets(t *testing.T) {
	client := &fakeWatchSyncPluginClient{exchangeResponse: &pluginv1.WatchSyncCredentialResponse{
		Fault: &pluginv1.WatchSyncFault{
			Code:        pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL,
			SafeMessage: "credentials " + testSecretValue + ", admin-app-key-7Q and nested-admin-key-9Z were rejected",
		},
	}}
	schema := &pluginv1.ConfigSchema{
		Key: "account",
		JsonSchema: `{
			"type":"object",
			"properties":{
				"base_url":{"type":"string","format":"uri"},
				"client_secret":{"type":"string","format":"password"}
			},
			"required":["base_url","client_secret"],
			"additionalProperties":false
		}`,
		AdminForm: &pluginv1.AdminFormDescriptor{Fields: []*pluginv1.AdminFormField{
			{Key: "base_url", Control: pluginv1.AdminFormControl_ADMIN_FORM_CONTROL_TEXT},
			// JSON Schema remains authoritative even when a form incorrectly
			// presents a credential as ordinary text.
			{Key: "client_secret", Control: pluginv1.AdminFormControl_ADMIN_FORM_CONTROL_TEXT},
		}},
	}
	provider, err := NewPluginProvider(PluginProviderOptions{
		InstallationID: 4, ProviderKey: testPluginProviderKey, CapabilityID: testPluginCapabilityID,
		Descriptor: &pluginv1.WatchSyncProviderDescriptor{AuthMethods: []pluginv1.WatchSyncAuthMethod{
			pluginv1.WatchSyncAuthMethod_WATCH_SYNC_AUTH_METHOD_API_KEY,
		}},
		ConnectionConfigSchema: []*pluginv1.ConfigSchema{schema},
		ResolveClient:          func(context.Context, int, string) (WatchSyncPluginClient, error) { return client, nil },
		ResolveConfig: func(context.Context, int) (*pluginv1.WatchSyncProviderConfig, error) {
			// An admin secret field holding an object is stored JSON-encoded.
			return &pluginv1.WatchSyncProviderConfig{SecretValues: map[string]string{
				"app.client_secret": "admin-app-key-7Q",
				"app.tokens":        `{"token":"nested-admin-key-9Z"}`,
			}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = provider.ConnectWithAPIKeyConfig(context.Background(), "input-token", ConnectionConfigValues{
		"account": {
			"base_url":      "https://floppy.example.com",
			"client_secret": testSecretValue,
		},
	})
	if !isWatchSyncInvalidCredentialError(err) {
		t.Fatalf("error = %#v", err)
	}
	config := client.exchangeRequest.GetProviderConfig()
	if config.GetValues()["account.base_url"] != "https://floppy.example.com" ||
		config.GetSecretValues()["account.client_secret"] != testSecretValue {
		t.Fatalf("provider config = %#v", config)
	}
	if _, exposed := config.GetValues()["account.client_secret"]; exposed {
		t.Fatal("JSON-schema password was exposed as a public provider value")
	}
	if strings.Contains(err.Error(), testSecretValue) || strings.Contains(err.Error(), "admin-app-key-7Q") || strings.Contains(err.Error(), "nested-admin-key-9Z") || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("connection secrets were not redacted: %q", err)
	}
}

func TestPluginProviderRedactsUndeclaredConnectionSecrets(t *testing.T) {
	const undeclaredSecret = "undeclared-connection-secret"
	client := &fakeWatchSyncPluginClient{exchangeResponse: &pluginv1.WatchSyncCredentialResponse{
		Fault: &pluginv1.WatchSyncFault{
			Code:        pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL,
			SafeMessage: "credentials " + undeclaredSecret + " were rejected",
		},
	}}
	// The schema permits additional properties, so an undeclared field reaches
	// the plugin classified as a secret and must be redacted like a declared one.
	schema := &pluginv1.ConfigSchema{
		Key:        "account",
		JsonSchema: `{"type":"object","properties":{"base_url":{"type":"string","format":"uri"}},"required":["base_url"]}`,
		AdminForm: &pluginv1.AdminFormDescriptor{Fields: []*pluginv1.AdminFormField{
			{Key: "base_url", Control: pluginv1.AdminFormControl_ADMIN_FORM_CONTROL_TEXT},
		}},
	}
	provider, err := NewPluginProvider(PluginProviderOptions{
		InstallationID: 4, ProviderKey: testPluginProviderKey, CapabilityID: testPluginCapabilityID,
		Descriptor: &pluginv1.WatchSyncProviderDescriptor{AuthMethods: []pluginv1.WatchSyncAuthMethod{
			pluginv1.WatchSyncAuthMethod_WATCH_SYNC_AUTH_METHOD_API_KEY,
		}},
		ConnectionConfigSchema: []*pluginv1.ConfigSchema{schema},
		ResolveClient:          func(context.Context, int, string) (WatchSyncPluginClient, error) { return client, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = provider.ConnectWithAPIKeyConfig(context.Background(), "input-token", ConnectionConfigValues{
		"account": {
			"base_url":  "https://floppy.example.com",
			"api_token": undeclaredSecret,
		},
	})
	if !isWatchSyncInvalidCredentialError(err) {
		t.Fatalf("error = %#v", err)
	}
	config := client.exchangeRequest.GetProviderConfig()
	if config.GetSecretValues()["account.api_token"] != undeclaredSecret {
		t.Fatalf("undeclared field was not classified as a secret: %#v", config)
	}
	if strings.Contains(err.Error(), undeclaredSecret) || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("undeclared connection secret was not redacted: %q", err)
	}
}

func TestPluginProviderMapsPerEventRateLimitAndKeepsSuccesses(t *testing.T) {
	client := &fakeWatchSyncPluginClient{applyResponse: &pluginv1.WatchSyncApplyEventsResponse{Results: []*pluginv1.WatchSyncApplyResult{
		{EventId: testWatchHistoryID, Status: pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED},
		{
			EventId: testSecondHistoryID,
			Status:  pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY,
			Fault: &pluginv1.WatchSyncFault{
				Code:        pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED,
				SafeMessage: "slow down",
				RetryAfter:  durationpb.New(45 * time.Second),
			},
		},
	}}}
	provider := testPluginProvider(t, client)
	result, err := provider.ExportHistory(context.Background(), ServerConfig{}, Connection{}, []LocalPlay{
		{HistoryID: testWatchHistoryID, Kind: historyimport.KindMovie},
		{HistoryID: testSecondHistoryID, Kind: historyimport.KindMovie},
		{HistoryID: "history-3", Kind: historyimport.KindMovie},
	})
	limited, ok := AsRateLimited(err)
	if !ok || limited.RetryAfter != 45*time.Second {
		t.Fatalf("error = %#v", err)
	}
	if len(result.Sent) != 1 || result.Sent[0] != testWatchHistoryID || len(result.Failed) != 0 {
		t.Fatalf("result = %#v", result)
	}
}

func TestPluginProviderNormalizesSecretsBeforeRedaction(t *testing.T) {
	message := safeApplyMessage(&pluginv1.WatchSyncApplyResult{Fault: &pluginv1.WatchSyncFault{
		SafeMessage: "credential line one line two was rejected",
	}}, "line one\nline two")
	if strings.Contains(message, "line one line two") || !strings.Contains(message, "[REDACTED]") {
		t.Fatalf("message was not redacted: %q", message)
	}
}

func TestPluginProviderPaginatesRemoteStateAndPersistsRotatedCredentials(t *testing.T) {
	now := time.Now().UTC()
	remote := func(key, imdb string) *pluginv1.WatchSyncRemoteState {
		return &pluginv1.WatchSyncRemoteState{
			ProviderItemKey: key,
			Media: &pluginv1.WatchSyncMedia{
				MediaType: pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE,
				Title:     "Movie", ExternalIds: map[string]string{"imdb": imdb},
			},
			Watched: &pluginv1.WatchSyncRemoteWatchedState{PlayCount: 1, LastWatchedAt: timestamppb.New(now)},
		}
	}
	client := &fakeWatchSyncPluginClient{listResponses: []*pluginv1.WatchSyncListRemoteStateResponse{
		{
			Items: []*pluginv1.WatchSyncRemoteState{remote(testOneValue, "tt1")}, NextPageToken: "page-2", CompleteSnapshot: true,
			UpdatedCredentials: &pluginv1.WatchSyncCredentials{
				AccessToken: "rotated", TokenType: testBearerTokenType, Scopes: []string{testHistoryScope},
			},
		},
		{Items: []*pluginv1.WatchSyncRemoteState{remote("two", "tt2")}, NextCursor: "cursor-2", CompleteSnapshot: true},
	}}
	conn := Connection{
		ID: "connection", Provider: testPluginProviderKey, UserID: 1, ProfileID: "profile",
		AccessToken: "old", SyncCursors: map[string]string{pluginWatchedCursorKey: testCursorOne},
	}
	repository := &fakePluginCredentialRepository{saved: conn}
	provider, err := NewPluginProvider(PluginProviderOptions{
		InstallationID: 4, ProviderKey: testPluginProviderKey, CapabilityID: testPluginCapabilityID,
		Descriptor: &pluginv1.WatchSyncProviderDescriptor{
			AuthMethods:   []pluginv1.WatchSyncAuthMethod{pluginv1.WatchSyncAuthMethod_WATCH_SYNC_AUTH_METHOD_API_KEY},
			ImportWatched: true, MaxBatchSize: 25,
		},
		ResolveClient: func(context.Context, int, string) (WatchSyncPluginClient, error) { return client, nil },
		Repository:    repository,
	})
	if err != nil {
		t.Fatal(err)
	}
	batch, err := provider.FetchWatchedBatch(context.Background(), ServerConfig{}, conn)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Rows) != 2 || batch.UpdatedCursors[pluginWatchedCursorKey] != "cursor-2" ||
		len(client.listRequests) != 2 || client.listRequests[0].GetCursor() != testCursorOne ||
		client.listRequests[1].GetCursor() != testCursorOne || client.listRequests[1].GetPageToken() != "page-2" {
		t.Fatalf("batch=%#v requests=%#v", batch, client.listRequests)
	}
	if repository.saved.AccessToken != "rotated" || repository.saved.Scopes[0] != testHistoryScope {
		t.Fatalf("persisted credentials = %#v", repository.saved)
	}
}

func ratingTestDescriptor(media ...pluginv1.WatchSyncMediaType) *pluginv1.WatchSyncProviderDescriptor {
	return &pluginv1.WatchSyncProviderDescriptor{
		AuthMethods:         []pluginv1.WatchSyncAuthMethod{pluginv1.WatchSyncAuthMethod_WATCH_SYNC_AUTH_METHOD_API_KEY},
		ImportRatings:       true,
		ExportRatings:       true,
		SupportedMediaTypes: media,
		MaxBatchSize:        25,
	}
}

func remoteRatingState(key string, mediaType pluginv1.WatchSyncMediaType, imdbID string, rating int32, ratedAt *timestamppb.Timestamp) *pluginv1.WatchSyncRemoteState {
	return &pluginv1.WatchSyncRemoteState{
		ProviderItemKey: key,
		Media:           &pluginv1.WatchSyncMedia{MediaType: mediaType, Title: "Title", ExternalIds: map[string]string{"imdb": imdbID}},
		Rating:          &pluginv1.WatchSyncRemoteRatingState{Rating: rating, RatedAt: ratedAt},
	}
}

// A complete snapshot that drops an unreadable rating cannot say which kind the
// row was, so it covers no kind and absent ratings stay unknown. A dropped
// tombstone reads as absent, which the snapshot already treats as removed.
func TestPluginProviderRatingSnapshotWithUnreadableRatingCoversNoKind(t *testing.T) {
	valid := remoteRatingState("m1", pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE, "tt1", 8, nil)
	for _, tc := range []struct {
		name      string
		complete  bool
		bad       *pluginv1.WatchSyncRemoteState
		wantKinds []string
		wantWarn  []string
	}{
		{
			name: "bad media", complete: true,
			bad:      remoteRatingState("x", pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_UNSPECIFIED, "tt2", 7, nil),
			wantWarn: []string{"watch sync plugin returned unsupported remote media", watchSyncIncompleteRatingSnapshotWarning},
		},
		{
			name: "nil item", complete: true,
			bad:      nil,
			wantWarn: []string{"watch sync plugin returned remote state without a rating", watchSyncIncompleteRatingSnapshotWarning},
		},
		{
			name: "bad tombstone keeps the snapshot", complete: true,
			bad:       &pluginv1.WatchSyncRemoteState{Rating: &pluginv1.WatchSyncRemoteRatingState{Removed: true}},
			wantKinds: []string{historyimport.KindMovie, historyimport.KindSeries},
			wantWarn:  []string{"watch sync plugin returned a rating tombstone without provider identity"},
		},
		{
			name:     "incremental read",
			bad:      remoteRatingState("", pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE, "tt2", 7, nil),
			wantWarn: []string{"watch sync plugin returned remote state without identity"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeWatchSyncPluginClient{listResponse: &pluginv1.WatchSyncListRemoteStateResponse{
				CompleteSnapshot: tc.complete,
				Items:            []*pluginv1.WatchSyncRemoteState{valid, tc.bad},
			}}
			provider := testPluginProviderWithDescriptor(t, client, ratingTestDescriptor(
				pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE,
				pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_SERIES,
			))
			batch, err := provider.FetchRatings(context.Background(), ServerConfig{}, Connection{})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(batch.SnapshotKinds, tc.wantKinds) {
				t.Fatalf("SnapshotKinds = %#v, want %#v", batch.SnapshotKinds, tc.wantKinds)
			}
			if !slices.Equal(batch.Warnings, tc.wantWarn) {
				t.Fatalf("warnings = %#v, want %#v", batch.Warnings, tc.wantWarn)
			}
			if len(batch.Rows) != 1 || batch.Rows[0].ProviderItemKey != "m1" {
				t.Fatalf("rows = %#v", batch.Rows)
			}
		})
	}
}

func TestPluginProviderRatingEventsCarryValueAndDistinctIDs(t *testing.T) {
	client := &fakeWatchSyncPluginClient{applyStatus: pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED}
	provider := testPluginProviderWithDescriptor(t, client, ratingTestDescriptor(
		pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE,
		pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_SERIES,
	))
	movie := LocalFavorite{MediaItemID: testMovieMediaID, Kind: historyimport.KindMovie, IMDbID: "tt1", ProviderItemKey: "imdb:tt1"}
	ratedAt := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	set := func(rating int, at time.Time) *pluginv1.WatchSyncEvent {
		t.Helper()
		result, err := provider.ExportRatings(context.Background(), ServerConfig{}, Connection{}, []LocalRating{{LocalFavorite: movie, Rating: rating, RatedAt: at}})
		if err != nil || len(result.Sent) != 1 || result.Sent[0] != testMovieMediaID {
			t.Fatalf("result=%#v err=%v", result, err)
		}
		return client.applyRequest.GetEvents()[0]
	}
	remove := func() *pluginv1.WatchSyncEvent {
		t.Helper()
		result, err := provider.RemoveRatings(context.Background(), ServerConfig{}, Connection{}, []LocalFavorite{movie})
		if err != nil || len(result.Sent) != 1 || result.Sent[0] != testMovieMediaID {
			t.Fatalf("result=%#v err=%v", result, err)
		}
		return client.applyRequest.GetEvents()[0]
	}

	event := set(8, ratedAt)
	wantID := fmt.Sprintf("%s:%s:8:%d", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SET_RATING, testMovieMediaID, ratedAt.UnixNano())
	if event.GetEventId() != wantID || event.GetOperation() != pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SET_RATING ||
		event.GetRating() != 8 || !event.GetOccurredAt().AsTime().Equal(ratedAt) || event.GetProviderItemKey() != "imdb:tt1" ||
		event.GetMedia().GetMediaType() != pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE || event.GetMedia().GetExternalIds()["imdb"] != "tt1" {
		t.Fatalf("set event = %#v", event)
	}
	if retry := set(8, ratedAt); retry.GetEventId() != event.GetEventId() {
		t.Fatalf("retry event ID = %q, want %q", retry.GetEventId(), event.GetEventId())
	}
	if rerated := set(8, ratedAt.Add(time.Hour)); rerated.GetEventId() == event.GetEventId() {
		t.Fatal("a later re-rate to the same value reused the event ID")
	}
	if changed := set(6, ratedAt); changed.GetEventId() == event.GetEventId() {
		t.Fatal("a different rating reused the event ID")
	}

	removedAt := ratedAt.Add(2 * time.Hour)
	provider.now = func() time.Time { return removedAt }
	removal := remove()
	wantID = fmt.Sprintf("%s:%s:%d", pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_REMOVE_RATING, testMovieMediaID, removedAt.UnixNano())
	if removal.GetEventId() != wantID || removal.GetOperation() != pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_REMOVE_RATING ||
		removal.GetRating() != 0 || removal.GetOccurredAt() != nil || removal.GetProviderItemKey() != "imdb:tt1" {
		t.Fatalf("remove event = %#v", removal)
	}
	provider.now = func() time.Time { return removedAt.Add(time.Hour) }
	if later := remove(); later.GetEventId() == removal.GetEventId() {
		t.Fatal("a later removal reused the event ID")
	}
}

func TestSupportedWatchSyncMediaTypesIgnoresTypesFromNewerSDKs(t *testing.T) {
	future := pluginv1.WatchSyncMediaType(99)
	supported, err := supportedWatchSyncMediaTypes(&pluginv1.WatchSyncProviderDescriptor{
		SupportedMediaTypes: []pluginv1.WatchSyncMediaType{pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE, future},
	})
	if err != nil {
		t.Fatalf("a future media type must not reject the plugin: %v", err)
	}
	if _, ok := supported[future]; ok || len(supported) != 1 {
		t.Fatalf("supported = %v, want only movie", supported)
	}
	if _, err := supportedWatchSyncMediaTypes(&pluginv1.WatchSyncProviderDescriptor{
		SupportedMediaTypes: []pluginv1.WatchSyncMediaType{future},
	}); err == nil {
		t.Fatal("a plugin with no media type this server supports must be rejected")
	}
	if _, err := supportedWatchSyncMediaTypes(&pluginv1.WatchSyncProviderDescriptor{
		SupportedMediaTypes: []pluginv1.WatchSyncMediaType{pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_UNSPECIFIED},
	}); err == nil {
		t.Fatal("an unspecified media type must still be rejected")
	}
}

var (
	_ DroppedImporter       = (*PluginProvider)(nil)
	_ DroppedExporter       = (*PluginProvider)(nil)
	_ RatingExportWatchGate = (*PluginProvider)(nil)
)

func droppedTestDescriptor(media ...pluginv1.WatchSyncMediaType) *pluginv1.WatchSyncProviderDescriptor {
	if len(media) == 0 {
		media = []pluginv1.WatchSyncMediaType{pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_SERIES}
	}
	return &pluginv1.WatchSyncProviderDescriptor{
		AuthMethods:         []pluginv1.WatchSyncAuthMethod{pluginv1.WatchSyncAuthMethod_WATCH_SYNC_AUTH_METHOD_API_KEY},
		SyncDropped:         true,
		SupportedMediaTypes: media,
		MaxBatchSize:        25,
	}
}

// A complete snapshot that cannot read a row may be hiding a series that is
// still dropped, so it is not complete, and the sync undrops nothing for it. An
// unreadable tombstone reads as absent, which the snapshot already treats as
// undropped.
func TestPluginProviderDroppedSnapshotWithUnreadableRowIsIncomplete(t *testing.T) {
	dropped := func(key string) *pluginv1.WatchSyncRemoteState {
		return &pluginv1.WatchSyncRemoteState{
			ProviderItemKey: key,
			Media: &pluginv1.WatchSyncMedia{
				MediaType:   pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_SERIES,
				Title:       "Show",
				ExternalIds: map[string]string{"tmdb": "201"},
			},
			Dropped: &pluginv1.WatchSyncRemoteListState{},
		}
	}
	for _, tc := range []struct {
		name         string
		bad          *pluginv1.WatchSyncRemoteState
		wantComplete bool
	}{
		{"missing key", dropped(""), false},
		{"missing dropped payload", &pluginv1.WatchSyncRemoteState{ProviderItemKey: "x", Media: dropped("x").GetMedia()}, false},
		{"bad tombstone", &pluginv1.WatchSyncRemoteState{Dropped: &pluginv1.WatchSyncRemoteListState{Removed: true}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeWatchSyncPluginClient{listResponse: &pluginv1.WatchSyncListRemoteStateResponse{
				CompleteSnapshot: true,
				Items:            []*pluginv1.WatchSyncRemoteState{dropped("s1"), tc.bad},
			}}
			provider := testPluginProviderWithDescriptor(t, client, droppedTestDescriptor())
			batch, err := provider.FetchDropped(context.Background(), ServerConfig{}, Connection{})
			if err != nil {
				t.Fatal(err)
			}
			if batch.Complete != tc.wantComplete {
				t.Fatalf("Complete = %v, want %v", batch.Complete, tc.wantComplete)
			}
			if len(batch.Rows) != 1 || batch.Rows[0].ProviderItemKey != "s1" {
				t.Fatalf("rows = %#v", batch.Rows)
			}
		})
	}
}

// A warning that echoes any secret the read carried, not only the tokens, is
// redacted before it reaches the sync run.
func TestPluginProviderRedactsEverySecretFromPageWarnings(t *testing.T) {
	client := &fakeWatchSyncPluginClient{listResponses: []*pluginv1.WatchSyncListRemoteStateResponse{{
		Warnings:   []string{"client app-secret-value and attribute attribute-secret-value"},
		NextCursor: "cursor-1",
	}}}
	provider, err := NewPluginProvider(PluginProviderOptions{
		InstallationID: 4,
		ProviderKey:    testPluginProviderKey,
		CapabilityID:   testPluginCapabilityID,
		Descriptor:     droppedTestDescriptor(),
		ResolveClient: func(context.Context, int, string) (WatchSyncPluginClient, error) {
			return client, nil
		},
		ResolveConfig: func(context.Context, int) (*pluginv1.WatchSyncProviderConfig, error) {
			return &pluginv1.WatchSyncProviderConfig{SecretValues: map[string]string{"app.client_secret": "app-secret-value"}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	batch, err := provider.FetchDropped(context.Background(), ServerConfig{}, Connection{
		AccessToken:      testSecretValue,
		SecretAttributes: map[string]string{"session": "attribute-secret-value"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(batch.Warnings, []string{"client [REDACTED] and attribute [REDACTED]"}) {
		t.Fatalf("warnings = %q, want both secrets redacted", batch.Warnings)
	}
}

// A stop Silo counts as finished, such as one inside the end credits below
// the watched threshold, reaches the provider as a play to the end, so a
// provider that judges completion from progress records the play. An
// unfinished stop keeps its real position.
func TestPluginProviderReportsFinishedStopAsPlayToTheEnd(t *testing.T) {
	for _, tc := range []struct {
		name         string
		completed    bool
		wantPosition float64
	}{
		{name: "finished", completed: true, wantPosition: 1440},
		{name: "unfinished", completed: false, wantPosition: 1100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeWatchSyncPluginClient{applyStatus: pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED}
			provider := testPluginProvider(t, client)
			err := provider.Stop(context.Background(), ServerConfig{}, Connection{}, ScrobbleEvent{
				PlaybackSessionID: "session-1",
				Kind:              historyimport.KindEpisode,
				PositionSeconds:   1100,
				DurationSeconds:   1440,
				Completed:         tc.completed,
			})
			if err != nil {
				t.Fatal(err)
			}
			events := client.applyRequest.GetEvents()
			if len(events) != 1 {
				t.Fatalf("apply request = %#v", client.applyRequest)
			}
			event := events[0]
			if event.GetPositionSeconds() != tc.wantPosition || event.GetCompletionPercent() != tc.wantPosition/1440*100 || event.GetCompleted() != tc.completed {
				t.Fatalf("event position %v, completion %v, completed %v; want position %v", event.GetPositionSeconds(), event.GetCompletionPercent(), event.GetCompleted(), tc.wantPosition)
			}
		})
	}
}
