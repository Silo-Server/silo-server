package playback

import (
	"encoding/json"
	"slices"

	"github.com/Silo-Server/silo-server/internal/nodepool"
)

// NodeAdvertisesTransportFeature reports whether node's stored capability
// report advertises feature, and is the report the node advertises now: a
// node whose advertised capability hash differs from the stored report's
// (an upgrade or downgrade the health sweep has not refetched yet) counts as
// not advertising it.
func NodeAdvertisesTransportFeature(node *nodepool.Node, feature string) bool {
	report := node.StoredCapabilities()
	if len(report) == 0 {
		return false
	}
	if advertised := node.AdvertisedCapabilitiesHash; advertised != nil &&
		(*advertised == "" || node.CapabilitiesHash == nil || *advertised != *node.CapabilitiesHash) {
		return false
	}
	var capabilities struct {
		TransportFeatures []string `json:"transport_features"`
	}
	return json.Unmarshal(report, &capabilities) == nil && slices.Contains(capabilities.TransportFeatures, feature)
}
