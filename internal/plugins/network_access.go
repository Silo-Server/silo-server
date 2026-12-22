package plugins

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/capability"

	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/pluginhost"
)

// ErrNetworkAccessProviderNotFound reports a provider slug no enabled
// installation declares. It is netaccess.ErrProviderNotFound.
var ErrNetworkAccessProviderNotFound = netaccess.ErrProviderNotFound

// ErrNetworkAccessHostUnknown reports a host id a connect or disconnect named
// that this deployment does not run a provider instance on.
var ErrNetworkAccessHostUnknown = errors.New("network access host unknown")

// NetworkAccessProvider is one enabled installation declaring
// network_access_provider.v1, as the capability endpoint lists it. It is read
// from the manifest descriptor; listing never launches the plugin.
type NetworkAccessProvider struct {
	InstallationID int
	CapabilityID   string
	// Provider is the stable slug (tailscale, netbird, ...) that keys the
	// admin routes and names the access path.
	Provider    string
	DisplayName string
}

// NetworkAccessHost identifies one process running an instance of a
// provider installation: the api server. ID is the instance-state scope
// ("api") so the two never disagree.
type NetworkAccessHost struct {
	ID   string
	Role string
	Name string
}

// NetworkAccessHostStatus is one host's answer. Status.State is
// netaccess.StateUnavailable when the plugin process is not running on the
// host or did not answer; Status.Error then says why when known.
type NetworkAccessHostStatus struct {
	Host   NetworkAccessHost
	Status netaccess.Status
}

// NetworkAccessReport is the admin view of one provider across every host.
type NetworkAccessReport struct {
	Provider NetworkAccessProvider
	Hosts    []NetworkAccessHostStatus
}

// NetworkAccessStatusSink receives the status a provider answered to an
// on-demand read or command, so the host's cached view (OAuth start
// origins, later stream URL selection) does not wait for the plugin's next
// push. *netaccess.Broker implements it.
type NetworkAccessStatusSink interface {
	IngressToken(installationID int) (string, bool)
	ReportFor(installationID int, token string, status netaccess.Status) (previous netaccess.Status, changed bool, accepted bool)
}

// NetworkAccessHostTimeout bounds one host's answer to a status read or a
// command, like the node force-reload.
const NetworkAccessHostTimeout = 10 * time.Second

// SetNetworkAccessHostInfo supplies the identity this process reports as a
// host; main wires the same HostInfoFunc the plugin host answers GetHostInfo
// with. Without it the host is reported as role api with an empty name.
func (s *Service) SetNetworkAccessHostInfo(info pluginhost.HostInfoFunc) {
	if s == nil {
		return
	}
	s.networkAccessHostInfo = info
}

// SetNetworkAccessStatusSink wires the status cache on-demand reads refresh.
func (s *Service) SetNetworkAccessStatusSink(sink NetworkAccessStatusSink) {
	if s == nil {
		return
	}
	s.networkAccessStatus = sink
}

// ListNetworkAccessProviders returns every enabled installation declaring
// network_access_provider.v1, in installation id order. An installation whose
// manifest cannot be read is logged and skipped rather than hiding the rest.
func (s *Service) ListNetworkAccessProviders(ctx context.Context) ([]NetworkAccessProvider, error) {
	if s == nil || s.installations == nil {
		return nil, nil
	}
	installations, err := s.installations.ListEnabledWithCapabilityTypes(ctx, []string{capability.NetworkAccessProvider})
	if err != nil {
		return nil, fmt.Errorf("list network access providers: %w", err)
	}
	providers := make([]NetworkAccessProvider, 0, len(installations))
	seen := make(map[string]int, len(installations))
	for _, installation := range installations {
		if installation == nil || installation.IsBuiltin() {
			continue
		}
		manifest, err := s.networkAccessManifest(ctx, installation)
		if err != nil {
			slog.WarnContext(ctx, "network access provider manifest unavailable; skipping", "component", "plugins",
				"installation_id", installation.ID, "plugin_id", installation.PluginID, "error", err)
			continue
		}
		descriptor, slug := pluginhost.NetworkAccessProviderCapability(manifest)
		if descriptor == nil {
			continue
		}
		// A slug names one provider per deployment. Installations are listed
		// in id order, so the oldest enabled one owns the slug and later
		// duplicates are skipped everywhere the slug is resolved and are
		// excluded from the resident set.
		if first, dup := seen[slug]; dup {
			slog.WarnContext(ctx, "network access provider slug is declared by more than one enabled installation; using the first", "component", "plugins",
				"provider", slug, "installation_id", first, "skipped_installation_id", installation.ID, "plugin_id", installation.PluginID)
			continue
		}
		seen[slug] = installation.ID
		providers = append(providers, NetworkAccessProvider{
			InstallationID: installation.ID,
			CapabilityID:   descriptor.GetId(),
			Provider:       slug,
			DisplayName:    networkAccessDisplayName(descriptor, slug),
		})
	}
	return providers, nil
}

// networkAccessManifest keeps a running provider discoverable and commandable
// during a transient manifest read failure. Enabled rows still control membership;
// a process from an older version cannot stand in for a replacement release.
func (s *Service) networkAccessManifest(ctx context.Context, installation *Installation) (*pluginv1.PluginManifest, error) {
	manifest, err := s.ReadInstalledManifest(ctx, installation)
	if err == nil || s.host == nil {
		return manifest, err
	}
	client, clientErr := s.host.Client(installation.ID)
	if clientErr == nil && manifestVersion(client.Manifest()) == installation.Version {
		return client.Manifest(), nil
	}
	return nil, err
}

func networkAccessDisplayName(descriptor *pluginv1.CapabilityDescriptor, slug string) string {
	if name := strings.TrimSpace(descriptor.GetNetworkAccessProvider().GetDisplayName()); name != "" {
		return name
	}
	if name := strings.TrimSpace(descriptor.GetDisplayName()); name != "" {
		return name
	}
	return slug
}

// networkAccessProvider resolves a slug to its installation.
func (s *Service) networkAccessProvider(ctx context.Context, slug string) (NetworkAccessProvider, error) {
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return NetworkAccessProvider{}, ErrNetworkAccessProviderNotFound
	}
	providers, err := s.ListNetworkAccessProviders(ctx)
	if err != nil {
		return NetworkAccessProvider{}, err
	}
	for _, provider := range providers {
		if provider.Provider == slug {
			return provider, nil
		}
	}
	return NetworkAccessProvider{}, ErrNetworkAccessProviderNotFound
}

// localNetworkAccessHost identifies this process as a host: the api host,
// named by HostInfo when it is wired. Only API servers run plugins.
func (s *Service) localNetworkAccessHost(ctx context.Context) NetworkAccessHost {
	host := NetworkAccessHost{ID: HostScopeAPI, Role: pluginhost.HostRoleAPI}
	if s.networkAccessHostInfo != nil {
		if info, err := s.networkAccessHostInfo(ctx); err == nil {
			host.Name = info.Name
		}
	}
	return host
}

// networkAccessCommand is one provider RPC applied to a host.
type networkAccessCommand func(ctx context.Context, client *pluginhost.NetworkAccessProviderClient) (*pluginv1.NetworkAccessStatus, error)

// networkAccessOperation names what a report applies to each targeted host.
type networkAccessOperation int

const (
	networkAccessRead networkAccessOperation = iota
	networkAccessConnect
	networkAccessDisconnect
)

func (op networkAccessOperation) command() networkAccessCommand {
	switch op {
	case networkAccessConnect:
		return func(ctx context.Context, client *pluginhost.NetworkAccessProviderClient) (*pluginv1.NetworkAccessStatus, error) {
			return client.Connect(ctx, &pluginv1.NetworkAccessConnectRequest{})
		}
	case networkAccessDisconnect:
		return func(ctx context.Context, client *pluginhost.NetworkAccessProviderClient) (*pluginv1.NetworkAccessStatus, error) {
			return client.Disconnect(ctx, &pluginv1.NetworkAccessDisconnectRequest{})
		}
	}
	return func(ctx context.Context, client *pluginhost.NetworkAccessProviderClient) (*pluginv1.NetworkAccessStatus, error) {
		return client.GetStatus(ctx, &pluginv1.NetworkAccessGetStatusRequest{})
	}
}

// NetworkAccessStatus reads the provider's live status on every host.
func (s *Service) NetworkAccessStatus(ctx context.Context, provider string) (NetworkAccessReport, error) {
	return s.networkAccessReport(ctx, provider, nil, networkAccessRead)
}

// ConnectNetworkAccess asks the provider on the named hosts (nil = every
// host) to bring the overlay up, and reports the status each host reached.
// Hosts not named answer their current status.
func (s *Service) ConnectNetworkAccess(ctx context.Context, provider string, hosts []string) (NetworkAccessReport, error) {
	return s.networkAccessReport(ctx, provider, hosts, networkAccessConnect)
}

// DisconnectNetworkAccess is the counterpart of ConnectNetworkAccess.
func (s *Service) DisconnectNetworkAccess(ctx context.Context, provider string, hosts []string) (NetworkAccessReport, error) {
	return s.networkAccessReport(ctx, provider, hosts, networkAccessDisconnect)
}

// networkAccessReport resolves the provider, checks the requested host ids,
// applies the operation to this host when it is targeted (targets nil
// targets every host) and otherwise reads its status. Only API servers run
// provider plugins, so this process is the one host reported.
func (s *Service) networkAccessReport(ctx context.Context, slug string, targets []string, op networkAccessOperation) (NetworkAccessReport, error) {
	if s == nil {
		return NetworkAccessReport{}, ErrNetworkAccessProviderNotFound
	}
	provider, err := s.networkAccessProvider(ctx, slug)
	if err != nil {
		return NetworkAccessReport{}, err
	}
	host := s.localNetworkAccessHost(ctx)
	apply := op
	if targets != nil {
		apply = networkAccessRead
		for _, id := range targets {
			if id = strings.TrimSpace(id); id != host.ID {
				return NetworkAccessReport{}, fmt.Errorf("%w: %q", ErrNetworkAccessHostUnknown, id)
			}
			apply = op
		}
	}
	hostCtx, cancel := context.WithTimeout(ctx, NetworkAccessHostTimeout)
	defer cancel()
	status := s.applyNetworkAccess(hostCtx, provider, apply.command())
	return NetworkAccessReport{Provider: provider, Hosts: []NetworkAccessHostStatus{{Host: host, Status: status}}}, nil
}

// applyNetworkAccess runs one RPC against the provider instance in this
// process. The process is never launched here: the resident supervisor owns
// that, and a host whose instance is not running answers unavailable with
// the supervisor's last error, so an admin sees why without a second read.
func (s *Service) applyNetworkAccess(ctx context.Context, provider NetworkAccessProvider, apply networkAccessCommand) netaccess.Status {
	unavailable := netaccess.Status{InstallationID: provider.InstallationID, Provider: provider.Provider, State: netaccess.StateUnavailable}
	// Every unavailable answer also replaces the cached status: whatever
	// origin the instance last pushed is not being served by a process this
	// host can reach, so the origin check and the node health report must
	// stop advertising it. The plugin's next push restores it.
	// The returned status carries no updated_at: the contract defines it as
	// when the host last heard from the provider, which an unavailable
	// answer is not. The cache stamps its own copy on Report.
	var ingressToken string
	if s.networkAccessStatus != nil {
		ingressToken, _ = s.networkAccessStatus.IngressToken(provider.InstallationID)
	}
	fail := func(reason string) netaccess.Status {
		unavailable.Error = reason
		if s.networkAccessStatus != nil {
			s.networkAccessStatus.ReportFor(provider.InstallationID, ingressToken, unavailable)
		}
		return unavailable
	}
	if s.host == nil {
		return fail("plugin host is not running")
	}
	pc, err := s.residentClient(ctx, provider.InstallationID)
	if err != nil {
		return fail(networkAccessUnavailableReason(err, s.RuntimeState(provider.InstallationID)))
	}
	client, err := pc.NetworkAccessProvider(provider.CapabilityID)
	if err != nil {
		return fail(err.Error())
	}
	ingressToken = client.IngressToken()
	reported, err := apply(ctx, client)
	if err != nil {
		return fail(err.Error())
	}
	status := pluginhost.NetworkAccessStatusFromProto(provider.InstallationID, provider.Provider, reported)
	status.UpdatedAt = time.Now()
	if s.networkAccessStatus != nil {
		s.networkAccessStatus.ReportFor(provider.InstallationID, ingressToken, status)
	}
	return status
}

func networkAccessUnavailableReason(err error, state RuntimeState) string {
	switch {
	case state.LastError != "":
		return fmt.Sprintf("plugin process is %s: %s", state.State, state.LastError)
	case state.State != "" && state.State != ResidentRunning:
		return "plugin process is " + string(state.State)
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return err.Error()
	case errors.Is(err, pluginhost.ErrPluginUnhealthy):
		return "plugin process is unhealthy"
	}
	return "plugin process is not running"
}
