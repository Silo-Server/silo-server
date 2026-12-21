package pluginhost

import (
	"context"
	"errors"

	"github.com/hashicorp/go-hclog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/requestsystem"
)

// RequestSystemCapability is the capability type of a plugin that runs a
// whole request system.
const RequestSystemCapability = "request_system.v1"

// RequestRecordStore keeps request records for RequestSystemHost.
// *requestsystem.Store implements it.
type RequestRecordStore interface {
	GetRecords(ctx context.Context, owner requestsystem.Owner, ids []string) ([]*pluginv1.RequestRecord, error)
	FindRecords(ctx context.Context, owner requestsystem.Owner, req *pluginv1.FindRequestRecordsRequest) ([]*pluginv1.RequestRecord, error)
	Commit(ctx context.Context, owner requestsystem.Owner, req *pluginv1.CommitRequestRecordsRequest) (*pluginv1.CommitRequestRecordsResponse, error)
}

// RequestSystemHostServer answers RequestSystemHost for one plugin instance.
// Every call works on the records of the owner it was built with.
type RequestSystemHostServer struct {
	pluginv1.UnimplementedRequestSystemHostServer
	records RequestRecordStore
	owner   requestsystem.Owner
	logger  hclog.Logger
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
	if h.requestRecords == nil || declared == 0 || installationID <= 0 {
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
	return &RequestSystemHostServer{records: records, owner: owner, logger: logger}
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
	records, err := s.records.FindRecords(ctx, s.owner, req)
	if err != nil {
		return nil, s.failure("FindRequestRecords", err)
	}
	return &pluginv1.FindRequestRecordsResponse{Records: records}, nil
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

// failure is what the plugin is told. A server fault is logged here and
// reaches the plugin without its cause.
func (s *RequestSystemHostServer) failure(call string, err error) error {
	if _, ok := errors.AsType[*requestsystem.InvalidWriteError](err); ok || errors.Is(err, requestsystem.ErrTooMany) {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	if errors.Is(err, requestsystem.ErrActionClosed) || errors.Is(err, requestsystem.ErrActionCommitted) {
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return status.FromContextError(err).Err()
	}
	s.logger.Error("request system host call failed", "call", call, "plugin_id", s.owner.PluginID, "error", err)
	return status.Error(codes.Internal, "request records are unavailable")
}
