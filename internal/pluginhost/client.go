package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	sdkmanifest "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
	sdkruntime "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
)

var (
	ErrClientNotFound     = errors.New("plugin client not found")
	ErrCapabilityNotFound = errors.New("plugin capability not found")
	ErrPluginUnhealthy    = errors.New("plugin is unhealthy")
)

type Client struct {
	installationID int
	startSeq       uint64
	ingressToken   string
	manifest       *pluginv1.PluginManifest
	rpc            *sdkruntime.Client
	capabilities   map[string]*pluginv1.CapabilityDescriptor

	mu        sync.RWMutex
	unhealthy bool
}

type MetadataProviderClient struct {
	client pluginv1.MetadataProviderClient
	// orders serves ListEpisodeOrders; nil when the capability does not
	// declare the episode_orders metadata key.
	orders  pluginv1.EpisodeOrdersClient
	timeout time.Duration
}

type ImageResolverClient struct {
	client  pluginv1.ImageResolverClient
	timeout time.Duration
}

type MarkerProviderClient struct {
	client  pluginv1.MarkerProviderClient
	timeout time.Duration
}

type MediaAnalyzerClient struct {
	client  pluginv1.MediaAnalyzerClient
	timeout time.Duration
}

type ScheduledTaskClient struct {
	client  pluginv1.ScheduledTaskClient
	timeout time.Duration
}

type ScanSourceClient struct {
	client  pluginv1.ScanSourceClient
	timeout time.Duration
}

type RequestRouterClient struct {
	client  pluginv1.RequestRouterClient
	timeout time.Duration
}

type EventConsumerClient struct {
	client  pluginv1.EventConsumerClient
	timeout time.Duration
}

// NotificationChannelClient drives one plugin's notification_channel.v1
// capabilities. The caller bounds each call; the notification system sets
// the timeouts the SDK documents.
type NotificationChannelClient struct {
	client       pluginv1.NotificationChannelClient
	capabilityID string
}

// IssueTrackerClient drives one plugin's issue_tracker.v1 capability. Each
// call carries the capability id and is bounded by DefaultIssueTrackerTimeout
// unless the caller set a shorter deadline.
type IssueTrackerClient struct {
	client       pluginv1.IssueTrackerClient
	messages     pluginv1.IssueTrackerMessagesClient
	capabilityID string
	timeout      time.Duration
}

// RequestSystemClient calls a request_system.v1 capability.
type RequestSystemClient struct {
	client       pluginv1.RequestSystemClient
	rules        pluginv1.RequestRulesClient
	importer     pluginv1.RequestImportClient
	capabilityID string
	timeout      time.Duration
}

type AuthProviderClient struct {
	client  pluginv1.AuthProviderClient
	checks  pluginv1.AuthProviderChecksClient
	network pluginv1.NetworkIdentityAuthClient
	timeout time.Duration
}

type HTTPRoutesClient struct {
	client  pluginv1.HttpRoutesClient
	timeout time.Duration
}

type WatchSyncProviderClient struct {
	client              pluginv1.WatchSyncProviderClient
	deviceAuthorization pluginv1.WatchSyncDeviceAuthorizationServiceClient
	customLists         pluginv1.WatchSyncCustomListServiceClient
	timeout             time.Duration
}

// NetworkAccessProviderClient drives one network_access_provider.v1 instance.
type NetworkAccessProviderClient struct {
	ingressToken string
	client       pluginv1.NetworkAccessProviderClient
	timeout      time.Duration
}

// ConfigurationChecksClient drives a plugin's ConfigurationChecks service.
type ConfigurationChecksClient struct {
	client  pluginv1.ConfigurationChecksClient
	timeout time.Duration
}

// NewConfigurationChecksClient wraps a configuration checks connection with
// the default timeout for tests outside pluginhost.
func NewConfigurationChecksClient(client pluginv1.ConfigurationChecksClient) *ConfigurationChecksClient {
	return &ConfigurationChecksClient{client: client, timeout: DefaultConfigurationCheckTimeout}
}

// IngressToken identifies the process that answers these provider RPCs.
func (c *NetworkAccessProviderClient) IngressToken() string { return c.ingressToken }

func newClient(installationID int, rpc *sdkruntime.Client, manifest *pluginv1.PluginManifest, startSeq uint64) *Client {
	capabilities := make(map[string]*pluginv1.CapabilityDescriptor, len(manifest.GetCapabilities()))
	for _, capability := range manifest.GetCapabilities() {
		capabilities[capabilityKey(capability.GetType(), capability.GetId())] = capability
	}

	return &Client{
		installationID: installationID,
		startSeq:       startSeq,
		manifest:       proto.CloneOf(manifest),
		rpc:            rpc,
		capabilities:   capabilities,
	}
}

func (c *Client) Manifest() *pluginv1.PluginManifest {
	return proto.CloneOf(c.manifest)
}

func (c *Client) Capabilities() []*pluginv1.CapabilityDescriptor {
	c.mu.RLock()
	defer c.mu.RUnlock()

	result := make([]*pluginv1.CapabilityDescriptor, 0, len(c.capabilities))
	for _, capability := range c.capabilities {
		result = append(result, proto.CloneOf(capability))
	}
	return result
}

func (c *Client) MetadataProvider(capabilityID string) (*MetadataProviderClient, error) {
	if err := c.requireCapability("metadata_provider.v1", capabilityID); err != nil {
		return nil, err
	}
	client := &MetadataProviderClient{
		client:  c.rpc.MetadataProvider(),
		timeout: DefaultMetadataTimeout,
	}
	c.mu.RLock()
	descriptor := c.capabilities[capabilityKey("metadata_provider.v1", capabilityID)]
	c.mu.RUnlock()
	if sdkmanifest.MetadataProviderSupportsEpisodeOrders(descriptor) {
		client.orders = c.rpc.EpisodeOrders()
	}
	return client, nil
}

func (c *Client) ImageResolver(capabilityID string) (*ImageResolverClient, error) {
	if err := c.requireCapability("image_resolver.v1", capabilityID); err != nil {
		return nil, err
	}
	return &ImageResolverClient{
		client:  c.rpc.ImageResolver(),
		timeout: DefaultMetadataTimeout,
	}, nil
}

func (c *Client) MarkerProvider(capabilityID string) (*MarkerProviderClient, error) {
	if err := c.requireCapability("marker_provider.v1", capabilityID); err != nil {
		return nil, err
	}
	return &MarkerProviderClient{
		client:  c.rpc.MarkerProvider(),
		timeout: DefaultMarkerProviderTimeout,
	}, nil
}

func (c *Client) MediaAnalyzer(capabilityID string) (*MediaAnalyzerClient, error) {
	if err := c.requireCapability("media_analyzer.v1", capabilityID); err != nil {
		return nil, err
	}
	return &MediaAnalyzerClient{
		client:  c.rpc.MediaAnalyzer(),
		timeout: DefaultAnalyzerTimeout,
	}, nil
}

func (c *Client) ScheduledTask(capabilityID string) (*ScheduledTaskClient, error) {
	if err := c.requireCapability("scheduled_task.v1", capabilityID); err != nil {
		return nil, err
	}
	return &ScheduledTaskClient{
		client:  c.rpc.ScheduledTask(),
		timeout: DefaultControlTimeout,
	}, nil
}

func (c *Client) ScanSource(capabilityID string) (*ScanSourceClient, error) {
	if err := c.requireCapability("scan_source.v1", capabilityID); err != nil {
		return nil, err
	}
	return &ScanSourceClient{
		client:  c.rpc.ScanSource(),
		timeout: DefaultScanSourceTimeout,
	}, nil
}

func (c *Client) RequestRouter(capabilityID string) (*RequestRouterClient, error) {
	if err := c.requireCapability("request_router.v1", capabilityID); err != nil {
		return nil, err
	}
	return &RequestRouterClient{
		client:  c.rpc.RequestRouter(),
		timeout: DefaultRequestRouterTimeout,
	}, nil
}

func (c *Client) EventConsumer(capabilityID string) (*EventConsumerClient, error) {
	if err := c.requireCapability("event_consumer.v1", capabilityID); err != nil {
		return nil, err
	}
	return &EventConsumerClient{
		client:  c.rpc.EventConsumer(),
		timeout: DefaultEventTimeout,
	}, nil
}

func (c *Client) NotificationChannel(capabilityID string) (*NotificationChannelClient, error) {
	if err := c.requireCapability("notification_channel.v1", capabilityID); err != nil {
		return nil, err
	}
	return &NotificationChannelClient{client: c.rpc.NotificationChannel(), capabilityID: capabilityID}, nil
}

func (c *Client) IssueTracker(capabilityID string) (*IssueTrackerClient, error) {
	if err := c.requireCapability("issue_tracker.v1", capabilityID); err != nil {
		return nil, err
	}
	return &IssueTrackerClient{client: c.rpc.IssueTracker(), messages: c.rpc.IssueTrackerMessages(), capabilityID: capabilityID,
		timeout: DefaultIssueTrackerTimeout}, nil
}

func (c *Client) RequestSystem(capabilityID string) (*RequestSystemClient, error) {
	if err := c.requireCapability(RequestSystemCapability, capabilityID); err != nil {
		return nil, err
	}
	return NewRequestSystemClient(c.rpc.RequestSystem(), c.rpc.RequestRules(), c.rpc.RequestImport(), capabilityID), nil
}

// NewRequestSystemClient calls one capability through client, and its rules
// through rules.
func NewRequestSystemClient(client pluginv1.RequestSystemClient, rules pluginv1.RequestRulesClient, importer pluginv1.RequestImportClient, capabilityID string) *RequestSystemClient {
	return &RequestSystemClient{client: client, rules: rules, importer: importer, capabilityID: capabilityID, timeout: DefaultControlTimeout}
}

func (c *Client) AuthProvider(capabilityID string) (*AuthProviderClient, error) {
	if err := c.requireCapability("auth_provider.v1", capabilityID); err != nil {
		return nil, err
	}
	return &AuthProviderClient{
		client:  c.rpc.AuthProvider(),
		checks:  c.rpc.AuthProviderChecks(),
		network: c.rpc.NetworkIdentityAuth(),
		timeout: DefaultAuthTimeout,
	}, nil
}

func (c *Client) HTTPRoutes(capabilityID string) (*HTTPRoutesClient, error) {
	if err := c.requireCapability("http_routes.v1", capabilityID); err != nil {
		return nil, err
	}
	return &HTTPRoutesClient{
		client:  c.rpc.HttpRoutes(),
		timeout: DefaultRouteTimeout,
	}, nil
}

func (c *Client) WatchSyncProvider(capabilityID string) (*WatchSyncProviderClient, error) {
	if err := c.requireCapability("watch_sync_provider.v1", capabilityID); err != nil {
		return nil, err
	}
	return &WatchSyncProviderClient{
		client:              c.rpc.WatchSyncProvider(),
		deviceAuthorization: c.rpc.WatchSyncDeviceAuthorization(),
		customLists:         c.rpc.WatchSyncCustomLists(),
		timeout:             DefaultWatchSyncTimeout,
	}, nil
}

// NetworkAccessProvider returns the typed client for the plugin's
// network_access_provider.v1 capability.
func (c *Client) NetworkAccessProvider(capabilityID string) (*NetworkAccessProviderClient, error) {
	if err := c.requireCapability("network_access_provider.v1", capabilityID); err != nil {
		return nil, err
	}
	return &NetworkAccessProviderClient{
		client:       c.rpc.NetworkAccessProvider(),
		ingressToken: c.ingressToken,
		timeout:      DefaultNetworkAccessTimeout,
	}, nil
}

// ConfigurationChecks returns the typed client for the plugin's
// ConfigurationChecks service when its manifest declares support.
func (c *Client) ConfigurationChecks() (*ConfigurationChecksClient, error) {
	c.mu.RLock()
	unhealthy := c.unhealthy
	c.mu.RUnlock()
	if unhealthy {
		return nil, ErrPluginUnhealthy
	}
	if !sdkmanifest.SupportsConfigurationCheck(c.manifest) {
		return nil, fmt.Errorf("%w: %s", ErrCapabilityNotFound, sdkmanifest.ConfigurationCheckKey)
	}
	return &ConfigurationChecksClient{
		client:  c.rpc.ConfigurationChecks(),
		timeout: DefaultConfigurationCheckTimeout,
	}, nil
}

// TestConfiguration asks the plugin to validate staged global configuration.
func (c *ConfigurationChecksClient) TestConfiguration(ctx context.Context, req *pluginv1.TestConfigurationRequest) (*pluginv1.TestConfigurationResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.TestConfiguration(callCtx, req)
}

func (c *Client) markUnhealthy() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.unhealthy = true
}

// Configure gives the running plugin its settings again.
func (c *Client) Configure(ctx context.Context, config []*pluginv1.ConfigEntry) error {
	callCtx, cancel := ensureDeadline(ctx, DefaultControlTimeout)
	defer cancel()
	_, err := c.rpc.Runtime().Configure(callCtx, &pluginv1.ConfigureRequest{Config: config})
	if status.Code(err) == codes.Unimplemented {
		return nil // the same plugin starts without settings, too
	}
	return err
}

func (c *Client) requireCapability(capabilityType, capabilityID string) error {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.unhealthy {
		return ErrPluginUnhealthy
	}

	descriptor, ok := c.capabilities[capabilityKey(capabilityType, capabilityID)]
	if !ok || descriptor == nil {
		return fmt.Errorf("%w: %s/%s", ErrCapabilityNotFound, capabilityType, capabilityID)
	}
	return nil
}

func (c *MetadataProviderClient) Search(ctx context.Context, req *pluginv1.SearchMetadataRequest) (*pluginv1.SearchMetadataResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.Search(callCtx, req)
}

func (c *MetadataProviderClient) GetMetadata(ctx context.Context, req *pluginv1.GetMetadataRequest) (*pluginv1.GetMetadataResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.GetMetadata(callCtx, req)
}

func (c *MetadataProviderClient) GetPersonDetail(ctx context.Context, req *pluginv1.GetPersonDetailRequest) (*pluginv1.GetPersonDetailResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.GetPersonDetail(callCtx, req)
}

func (c *MetadataProviderClient) GetSeasons(ctx context.Context, req *pluginv1.GetSeasonsRequest) (*pluginv1.GetSeasonsResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.GetSeasons(callCtx, req)
}

// SupportsEpisodeOrders reports whether the provider lists episode orders
// and serves the ordering field of GetSeasons and GetEpisodes.
func (c *MetadataProviderClient) SupportsEpisodeOrders() bool { return c.orders != nil }

// ListEpisodeOrders lists the series' episode orders. A provider without
// the capability answers ErrCapabilityNotFound.
func (c *MetadataProviderClient) ListEpisodeOrders(ctx context.Context, req *pluginv1.ListEpisodeOrdersRequest) (*pluginv1.ListEpisodeOrdersResponse, error) {
	if c.orders == nil {
		return nil, fmt.Errorf("%w: %s", ErrCapabilityNotFound, sdkmanifest.EpisodeOrdersKey)
	}
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.orders.ListEpisodeOrders(callCtx, req)
}

func (c *MetadataProviderClient) GetEpisodes(ctx context.Context, req *pluginv1.GetEpisodesRequest) (*pluginv1.GetEpisodesResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.GetEpisodes(callCtx, req)
}

func (c *MetadataProviderClient) GetImages(ctx context.Context, req *pluginv1.GetImagesRequest) (*pluginv1.GetImagesResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.GetImages(callCtx, req)
}

func (c *MetadataProviderClient) ResolveImageURL(ctx context.Context, req *pluginv1.ResolveImageURLRequest) (*pluginv1.ResolveImageURLResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.ResolveImageURL(callCtx, req)
}

func (c *MetadataProviderClient) ResolveImageURLs(ctx context.Context, req *pluginv1.ResolveImageURLsRequest) (*pluginv1.ResolveImageURLsResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.ResolveImageURLs(callCtx, req)
}

func (c *ImageResolverClient) ResolveImageURL(ctx context.Context, req *pluginv1.ResolveImageURLRequest) (*pluginv1.ResolveImageURLResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.ResolveImageURL(callCtx, req)
}

func (c *ImageResolverClient) ResolveImageURLs(ctx context.Context, req *pluginv1.ResolveImageURLsRequest) (*pluginv1.ResolveImageURLsResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.ResolveImageURLs(callCtx, req)
}

func (c *MarkerProviderClient) FetchMarkers(ctx context.Context, req *pluginv1.FetchMarkersRequest) (*pluginv1.FetchMarkersResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.FetchMarkers(callCtx, req)
}

func (c *MarkerProviderClient) SubmitMarker(ctx context.Context, req *pluginv1.SubmitMarkerRequest) (*pluginv1.SubmitMarkerResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.SubmitMarker(callCtx, req)
}

func (c *MarkerProviderClient) GetMarkerProviderStats(ctx context.Context, req *pluginv1.GetMarkerProviderStatsRequest) (*pluginv1.MarkerProviderStatsResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.GetMarkerProviderStats(callCtx, req)
}

func (c *MediaAnalyzerClient) Analyze(ctx context.Context, req *pluginv1.AnalyzeMediaRequest) (*pluginv1.AnalyzeMediaResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.Analyze(callCtx, req)
}

func (c *ScheduledTaskClient) Run(ctx context.Context, req *pluginv1.RunScheduledTaskRequest) (*pluginv1.RunScheduledTaskResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.Run(callCtx, req)
}

// PollChanges calls the plugin with the host's per-call deadline. When the
// call fails because that deadline passed or the caller canceled, the returned
// error also wraps the context error, so callers can tell a host-side timeout
// or cancellation (errors.Is) from a status code the plugin chose itself.
func (c *ScanSourceClient) PollChanges(ctx context.Context, req *pluginv1.PollChangesRequest) (*pluginv1.PollChangesResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	resp, err := c.client.PollChanges(callCtx, req)
	if err != nil {
		if ctxErr := callCtx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("%w: %w", ctxErr, err)
		}
	}
	return resp, err
}

func (c *RequestRouterClient) Fulfill(ctx context.Context, req *pluginv1.FulfillRequest) (*pluginv1.FulfillResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.Fulfill(callCtx, req)
}

func (c *RequestRouterClient) CheckStatus(ctx context.Context, req *pluginv1.CheckStatusRequest) (*pluginv1.CheckStatusResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.CheckStatus(callCtx, req)
}

func (c *RequestRouterClient) ListConfigOptions(ctx context.Context, req *pluginv1.ListConfigOptionsRequest) (*pluginv1.ListConfigOptionsResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.ListConfigOptions(callCtx, req)
}

func (c *RequestRouterClient) TestConnection(ctx context.Context, req *pluginv1.TestConnectionRequest) (*pluginv1.TestConnectionResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.TestConnection(callCtx, req)
}

func (c *RequestRouterClient) Validate(ctx context.Context, req *pluginv1.ValidateRequest) (*pluginv1.ValidateResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.Validate(callCtx, req)
}

// CreateIssue files an issue, or finds the one filed for the same Silo issue.
func (c *IssueTrackerClient) CreateIssue(ctx context.Context, req *pluginv1.CreateTrackerIssueRequest) (*pluginv1.CreateTrackerIssueResponse, error) {
	req.CapabilityId = c.capabilityID
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.CreateIssue(callCtx, req)
}

// Describe reports what the plugin offers.
func (c *RequestSystemClient) Describe(ctx context.Context) (*pluginv1.DescribeRequestSystemResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.Describe(callCtx, &pluginv1.DescribeRequestSystemRequest{CapabilityId: c.capabilityID})
}

// Act performs one action. The caller sets the deadline.
func (c *RequestSystemClient) Act(ctx context.Context, req *pluginv1.RequestActionRequest) (*pluginv1.RequestActionResponse, error) {
	req.CapabilityId = c.capabilityID
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.Act(callCtx, req)
}

// Handle delivers events. The caller sets the deadline.
func (c *RequestSystemClient) Handle(ctx context.Context, events []*pluginv1.RequestEvent) (*pluginv1.HandleRequestEventsResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.Handle(callCtx, &pluginv1.HandleRequestEventsRequest{CapabilityId: c.capabilityID, Events: events})
}

// FindTitles searches for titles of a type Silo cannot look up, or looks one
// up. The caller sets the deadline.
func (c *RequestSystemClient) FindTitles(ctx context.Context, req *pluginv1.FindRequestTitlesRequest) (*pluginv1.FindRequestTitlesResponse, error) {
	req.CapabilityId = c.capabilityID
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.FindTitles(callCtx, req)
}

// PlanImport maps this installation's router settings into plugin settings.
func (c *RequestSystemClient) PlanImport(ctx context.Context, req *pluginv1.PlanRequestImportRequest) (*pluginv1.PlanRequestImportResponse, error) {
	req.CapabilityId = c.capabilityID
	callCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.importer.PlanImport(callCtx, req)
}

// RuleForm asks what a rule can set. The caller sets the deadline.
func (c *RequestSystemClient) RuleForm(ctx context.Context, req *pluginv1.RequestRuleFormRequest) (*pluginv1.RequestRuleFormResponse, error) {
	req.CapabilityId = c.capabilityID
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.rules.RuleForm(callCtx, req)
}

// DescribeRules asks what rules do. The caller sets the deadline.
func (c *RequestSystemClient) DescribeRules(ctx context.Context, req *pluginv1.DescribeRequestRulesRequest) (*pluginv1.DescribeRequestRulesResponse, error) {
	req.CapabilityId = c.capabilityID
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.rules.DescribeRules(callCtx, req)
}

// FindIssue looks up the issue filed for a Silo issue, filing nothing.
func (c *IssueTrackerClient) FindIssue(ctx context.Context, req *pluginv1.FindTrackerIssueRequest) (*pluginv1.FindTrackerIssueResponse, error) {
	req.CapabilityId = c.capabilityID
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.FindIssue(callCtx, req)
}

// GetIssues reads the status of issues filed earlier.
func (c *IssueTrackerClient) GetIssues(ctx context.Context, req *pluginv1.GetTrackerIssuesRequest) (*pluginv1.GetTrackerIssuesResponse, error) {
	req.CapabilityId = c.capabilityID
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.GetIssues(callCtx, req)
}

// SetIssueStatus opens or resolves an issue filed earlier.
func (c *IssueTrackerClient) SetIssueStatus(ctx context.Context, req *pluginv1.SetTrackerIssueStatusRequest) (*pluginv1.SetTrackerIssueStatusResponse, error) {
	req.CapabilityId = c.capabilityID
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.SetIssueStatus(callCtx, req)
}

// PostMessage relays a Silo comment to an issue filed earlier, on the
// separate IssueTrackerMessages service. Call it only for a capability that
// declares relays_messages.
func (c *IssueTrackerClient) PostMessage(ctx context.Context, req *pluginv1.PostTrackerMessageRequest) (*pluginv1.PostTrackerMessageResponse, error) {
	req.CapabilityId = c.capabilityID
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.messages.PostMessage(callCtx, req)
}

// GetMessages reads the tracker's messages on an issue after a cursor, on
// IssueTrackerMessages. Call it only for a capability that declares
// relays_messages.
func (c *IssueTrackerClient) GetMessages(ctx context.Context, req *pluginv1.GetTrackerMessagesRequest) (*pluginv1.GetTrackerMessagesResponse, error) {
	req.CapabilityId = c.capabilityID
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.messages.GetMessages(callCtx, req)
}

// TestConnection checks that the tracker answers with a connection.
func (c *IssueTrackerClient) TestConnection(ctx context.Context, req *pluginv1.TestTrackerConnectionRequest) (*pluginv1.TestTrackerConnectionResponse, error) {
	req.CapabilityId = c.capabilityID
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.TestConnection(callCtx, req)
}

// Validate checks a connection's settings without contacting the tracker.
func (c *IssueTrackerClient) Validate(ctx context.Context, req *pluginv1.ValidateTrackerConnectionRequest) (*pluginv1.ValidateTrackerConnectionResponse, error) {
	req.CapabilityId = c.capabilityID
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.Validate(callCtx, req)
}

// ValidateDestination asks the plugin whether a destination's settings
// work. The request names this client's capability.
func (c *NotificationChannelClient) ValidateDestination(ctx context.Context, req *pluginv1.ValidateNotificationDestinationRequest) (*pluginv1.ValidateNotificationDestinationResponse, error) {
	req.CapabilityId = c.capabilityID
	return c.client.ValidateDestination(ctx, req)
}

// SendNotification asks the plugin to deliver one message. The request
// names this client's capability.
func (c *NotificationChannelClient) SendNotification(ctx context.Context, req *pluginv1.SendNotificationRequest) (*pluginv1.SendNotificationResponse, error) {
	req.CapabilityId = c.capabilityID
	return c.client.SendNotification(ctx, req)
}

func (c *EventConsumerClient) HandleEvent(ctx context.Context, req *pluginv1.HandleEventRequest) (*pluginv1.HandleEventResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.HandleEvent(callCtx, req)
}

func (c *AuthProviderClient) Authenticate(ctx context.Context, req *pluginv1.AuthenticateRequest) (*pluginv1.AuthenticateResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.Authenticate(callCtx, req)
}

func (c *AuthProviderClient) InitAuthorize(ctx context.Context, req *pluginv1.InitAuthorizeRequest) (*pluginv1.InitAuthorizeResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.InitAuthorize(callCtx, req)
}

func (c *AuthProviderClient) ExchangeCode(ctx context.Context, req *pluginv1.ExchangeCodeRequest) (*pluginv1.AuthenticateResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.ExchangeCode(callCtx, req)
}

// TestConnection asks the plugin to test staged settings. Plugins built
// before SDK v0.22.0 answer codes.Unimplemented.
func (c *AuthProviderClient) TestConnection(ctx context.Context, req *pluginv1.AuthTestConnectionRequest) (*pluginv1.AuthTestConnectionResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.checks.TestConnection(callCtx, req)
}

// CheckAccount re-checks one account with the provider. Plugins built
// before SDK v0.22.0 answer codes.Unimplemented.
func (c *AuthProviderClient) CheckAccount(ctx context.Context, req *pluginv1.CheckAccountRequest) (*pluginv1.CheckAccountResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.checks.CheckAccount(callCtx, req)
}

// AuthenticatePeer asks a network provider who the overlay peer of a request
// it proxied is. Plugins without the "network" auth mode answer
// codes.Unimplemented.
func (c *AuthProviderClient) AuthenticatePeer(ctx context.Context, req *pluginv1.AuthenticatePeerRequest) (*pluginv1.AuthenticateResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.network.AuthenticatePeer(callCtx, req)
}

// EndSessionUrl asks the plugin for the provider logout URL. Plugins built
// before SDK v0.22.0 answer codes.Unimplemented.
func (c *AuthProviderClient) EndSessionUrl(ctx context.Context, req *pluginv1.AuthEndSessionUrlRequest) (*pluginv1.AuthEndSessionUrlResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.checks.EndSessionUrl(callCtx, req)
}

func (c *HTTPRoutesClient) Handle(ctx context.Context, req *pluginv1.HandleHTTPRequest) (*pluginv1.HandleHTTPResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.Handle(callCtx, req)
}

func (c *WatchSyncProviderClient) ExchangeAPIKey(ctx context.Context, req *pluginv1.WatchSyncExchangeAPIKeyRequest) (*pluginv1.WatchSyncCredentialResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.ExchangeAPIKey(callCtx, req)
}

func (c *WatchSyncProviderClient) StartDeviceAuthorization(ctx context.Context, req *pluginv1.WatchSyncDeviceAuthorizationServiceStartRequest) (*pluginv1.WatchSyncDeviceAuthorizationServiceStartResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.deviceAuthorization.Start(callCtx, req)
}

func (c *WatchSyncProviderClient) PollDeviceAuthorization(ctx context.Context, req *pluginv1.WatchSyncDeviceAuthorizationServicePollRequest) (*pluginv1.WatchSyncDeviceAuthorizationServicePollResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.deviceAuthorization.Poll(callCtx, req)
}

// ListCustomLists asks for the lists of the connected account. Plugins that
// don't set provides_custom_lists answer codes.Unimplemented.
func (c *WatchSyncProviderClient) ListCustomLists(ctx context.Context, req *pluginv1.WatchSyncCustomListServiceListCustomListsRequest) (*pluginv1.WatchSyncCustomListServiceListCustomListsResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.customLists.ListCustomLists(callCtx, req)
}

// ListCustomListItems asks for one page of a list's items. Plugins that
// don't set provides_custom_lists answer codes.Unimplemented.
func (c *WatchSyncProviderClient) ListCustomListItems(ctx context.Context, req *pluginv1.WatchSyncCustomListServiceListCustomListItemsRequest) (*pluginv1.WatchSyncCustomListServiceListCustomListItemsResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.customLists.ListCustomListItems(callCtx, req)
}

func (c *WatchSyncProviderClient) RefreshCredentials(ctx context.Context, req *pluginv1.WatchSyncRefreshCredentialsRequest) (*pluginv1.WatchSyncCredentialResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.RefreshCredentials(callCtx, req)
}

func (c *WatchSyncProviderClient) GetAccount(ctx context.Context, req *pluginv1.WatchSyncGetAccountRequest) (*pluginv1.WatchSyncGetAccountResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.GetAccount(callCtx, req)
}

func (c *WatchSyncProviderClient) ApplyEvents(ctx context.Context, req *pluginv1.WatchSyncApplyEventsRequest) (*pluginv1.WatchSyncApplyEventsResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.ApplyEvents(callCtx, req)
}

func (c *WatchSyncProviderClient) ListRemoteState(ctx context.Context, req *pluginv1.WatchSyncListRemoteStateRequest) (*pluginv1.WatchSyncListRemoteStateResponse, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.ListRemoteState(callCtx, req)
}

func (c *NetworkAccessProviderClient) Connect(ctx context.Context, req *pluginv1.NetworkAccessConnectRequest) (*pluginv1.NetworkAccessStatus, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.Connect(callCtx, req)
}

func (c *NetworkAccessProviderClient) Disconnect(ctx context.Context, req *pluginv1.NetworkAccessDisconnectRequest) (*pluginv1.NetworkAccessStatus, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.Disconnect(callCtx, req)
}

func (c *NetworkAccessProviderClient) GetStatus(ctx context.Context, req *pluginv1.NetworkAccessGetStatusRequest) (*pluginv1.NetworkAccessStatus, error) {
	callCtx, cancel := ensureDeadline(ctx, c.timeout)
	defer cancel()
	return c.client.GetStatus(callCtx, req)
}

func ensureDeadline(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

func capabilityKey(capabilityType, capabilityID string) string {
	return capabilityType + "\x00" + capabilityID
}
