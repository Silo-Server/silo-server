package noderouting

import (
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodepool"
)

// ResolveLive reserves an executor for a shared channel. Live media always
// goes through the API's viewer checks. No viewer, including a device on a
// direct connection, is ever assigned a proxy origin.
func ResolveLive(planner nodepool.RoutePlanner, ingestID string, policy config.PlaybackRoutingPolicy, kind nodepool.JobKind, eligible func(*nodepool.Node) bool) (Decision, error) {
	request := ResolveRequest{
		Request:   Request{Policy: policy, Workload: WorkloadRemux, Delivery: DeliveryHLSRemux, ProxyAllowed: false},
		SessionID: ingestID, TranscodesAudio: kind == nodepool.JobKindAudioTranscode, TranscodeEligible: eligible,
	}
	if kind == nodepool.JobKindVideoTranscode {
		request.Workload, request.Delivery = WorkloadVideoTranscode, DeliveryHLSVideo
	}
	return Resolve(planner, request)
}
