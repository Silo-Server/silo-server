package pluginhost

import (
	"context"
	"errors"

	"github.com/hashicorp/go-hclog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	contract "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	"github.com/Silo-Server/silo-server/internal/requestsystem"
)

// RequestSystemCapability is the capability type of a plugin that runs a
// whole request system.
const RequestSystemCapability = "request_system.v1"

// RequestRecordStore keeps request records for RequestSystemHost.
// *requestsystem.Store implements it.
type RequestRecordStore interface {
	GetRecords(ctx context.Context, owner requestsystem.Owner, ids []string) ([]*pluginv1.RequestRecord, error)
	FindRecords(ctx context.Context, owner requestsystem.Owner, req *pluginv1.FindRequestRecordsRequest) ([]*pluginv1.RequestRecord, string, error)
	OwnRecords(ctx context.Context, owner requestsystem.Owner, req *pluginv1.ListRequestRecordsRequest) ([]*pluginv1.RequestRecord, string, error)
	Commit(ctx context.Context, owner requestsystem.Owner, req *pluginv1.CommitRequestRecordsRequest) (*pluginv1.CommitRequestRecordsResponse, error)
}

// RequestLibrary answers GetLibraryFacts. *library.Facts implements it.
type RequestLibrary interface {
	GetLibraryFacts(ctx context.Context, owner requestsystem.Owner, req *pluginv1.GetLibraryFactsRequest) (*pluginv1.GetLibraryFactsResponse, error)
}

// RequestNotifier answers NotifyRequest. *notices.Notifier implements it.
type RequestNotifier interface {
	NotifyRequest(ctx context.Context, owner requestsystem.Owner, req *pluginv1.NotifyRequestRequest) error
}

// RequestServices is everything RequestSystemHost needs, as the value of
// Config.RequestRecords. Records alone serve the calls about records.
type RequestServices struct {
	RequestRecordStore
	RequestLibrary
	RequestNotifier
}

// RequestSystemHostServer answers RequestSystemHost for one plugin instance.
// Every call works on the records of the owner it was built with.
type RequestSystemHostServer struct {
	pluginv1.UnimplementedRequestSystemHostServer
	records  RequestRecordStore
	library  RequestLibrary  // nil when not configured
	notifier RequestNotifier // nil when not configured
	owner    requestsystem.Owner
	logger   hclog.Logger
}

// requestSystemServer returns the service for one plugin instance, or nil for
// one that gets none. The service's calls do not name a capability, so a
// manifest that declares two leaves no way to tell whose records a call means.
// Config test runs (negative installation IDs) run unsaved settings and must
// not touch stored requests.
func (h *Host) requestSystemServer(manifest *pluginv1.PluginManifest, installationID int) *RequestSystemHostServer {
	owner := requestsystem.Owner{PluginID: manifest.GetPluginId()}
	declared := 0
	for _, capability := range manifest.GetCapabilities() {
		if capability.GetType() == RequestSystemCapability {
			owner.CapabilityID = capability.GetId()
			declared++
		}
	}
	if h.requestRecords == nil || declared == 0 || installationID <= 0 || owner.PluginID == requestsystem.ManualPluginID {
		return nil
	}
	if declared > 1 || owner.PluginID == "" || owner.CapabilityID == "" {
		h.logger.Error("plugin must declare one request_system.v1 capability to store requests",
			"plugin_id", owner.PluginID, "installation_id", installationID, "declared", declared)
		return nil
	}
	return NewRequestSystemHostServer(h.requestRecords, owner, h.logger)
}

// NewRequestSystemHostServer builds the server for one plugin instance.
func NewRequestSystemHostServer(records RequestRecordStore, owner requestsystem.Owner, logger hclog.Logger) *RequestSystemHostServer {
	if logger == nil {
		logger = hclog.NewNullLogger()
	}
	server := &RequestSystemHostServer{records: records, owner: owner, logger: logger}
	if services, ok := records.(RequestServices); ok {
		server.records, server.library, server.notifier = services.RequestRecordStore, services.RequestLibrary, services.RequestNotifier
	}
	return server
}

// GetRequestRecords returns the plugin's records with these IDs.
func (s *RequestSystemHostServer) GetRequestRecords(ctx context.Context, req *pluginv1.GetRequestRecordsRequest) (*pluginv1.GetRequestRecordsResponse, error) {
	records, err := s.records.GetRecords(ctx, s.owner, req.GetIds())
	if err != nil {
		return nil, s.failure("GetRequestRecords", err)
	}
	return &pluginv1.GetRequestRecordsResponse{Records: records}, nil
}

// FindRequestRecords returns the plugin's records for a title or unique key.
func (s *RequestSystemHostServer) FindRequestRecords(ctx context.Context, req *pluginv1.FindRequestRecordsRequest) (*pluginv1.FindRequestRecordsResponse, error) {
	records, next, err := s.records.FindRecords(ctx, s.owner, req)
	if err != nil {
		return nil, s.failure("FindRequestRecords", err)
	}
	return &pluginv1.FindRequestRecordsResponse{Records: records, NextPageToken: next}, nil
}

// ListRequestRecords returns the plugin's own records.
func (s *RequestSystemHostServer) ListRequestRecords(ctx context.Context, req *pluginv1.ListRequestRecordsRequest) (*pluginv1.ListRequestRecordsResponse, error) {
	records, next, err := s.records.OwnRecords(ctx, s.owner, req)
	if err != nil {
		return nil, s.failure("ListRequestRecords", err)
	}
	return &pluginv1.ListRequestRecordsResponse{Records: records, NextPageToken: next}, nil
}

// CommitRequestRecords applies the plugin's writes, all or none. A conflict
// the plugin has to expect is the response's problem, not an error.
func (s *RequestSystemHostServer) CommitRequestRecords(ctx context.Context, req *pluginv1.CommitRequestRecordsRequest) (*pluginv1.CommitRequestRecordsResponse, error) {
	response, err := s.records.Commit(ctx, s.owner, req)
	if err != nil {
		return nil, s.failure("CommitRequestRecords", err)
	}
	return response, nil
}

// GetLibraryFacts returns what the library holds of some titles, for the whole
// server or for one person.
func (s *RequestSystemHostServer) GetLibraryFacts(ctx context.Context, req *pluginv1.GetLibraryFactsRequest) (*pluginv1.GetLibraryFactsResponse, error) {
	if s.library == nil {
		return s.UnimplementedRequestSystemHostServer.GetLibraryFacts(ctx, req)
	}
	if (req.GetAccountId() == "") != (req.GetProfileId() == "") {
		return nil, status.Error(codes.InvalidArgument, "account_id and profile_id go together")
	}
	facts, err := s.library.GetLibraryFacts(ctx, s.owner, req)
	if err != nil {
		return nil, s.failure("GetLibraryFacts", err)
	}
	return facts, nil
}

// NotifyRequest tells people about one of the plugin's records.
func (s *RequestSystemHostServer) NotifyRequest(ctx context.Context, req *pluginv1.NotifyRequestRequest) (*pluginv1.NotifyRequestResponse, error) {
	if s.notifier == nil {
		return s.UnimplementedRequestSystemHostServer.NotifyRequest(ctx, req)
	}
	if err := contract.ValidateNotification(req); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := s.notifier.NotifyRequest(ctx, s.owner, req); err != nil {
		return nil, s.failure("NotifyRequest", err)
	}
	return &pluginv1.NotifyRequestResponse{}, nil
}

// failure is what the plugin is told. A server fault is logged here and
// reaches the plugin without its cause.
func (s *RequestSystemHostServer) failure(call string, err error) error {
	if _, ok := errors.AsType[*requestsystem.InvalidWriteError](err); ok || errors.Is(err, requestsystem.ErrTooMany) || errors.Is(err, requestsystem.ErrPageToken) {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	if errors.Is(err, requestsystem.ErrRecordNotFound) {
		return status.Error(codes.NotFound, err.Error())
	}
	if errors.Is(err, requestsystem.ErrActionClosed) || errors.Is(err, requestsystem.ErrActionCommitted) {
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return status.FromContextError(err).Err()
	}
	s.logger.Error("request system host call failed", "call", call, "plugin_id", s.owner.PluginID, "error", err)
	return status.Error(codes.Internal, "the request system host is unavailable")
}
