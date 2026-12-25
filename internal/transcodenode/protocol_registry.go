package transcodenode

import (
	"time"

	"github.com/Silo-Server/silo-server/internal/downloadstorage"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodemetrics"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/workerprotocol"
	"github.com/danielgtaylor/huma/v2"
)

type statusResponse struct {
	Status      string                           `json:"status"`
	ActiveJobs  int32                            `json:"active_jobs"`
	Sessions    []string                         `json:"sessions"`
	System      *nodemetrics.SystemStats         `json:"system,omitempty"`
	GPU         []nodemetrics.GPUStats           `json:"gpu,omitempty"`
	Attribution *nodemetrics.ResourceAttribution `json:"attribution,omitempty"`
	SampledAt   time.Time                        `json:"sampled_at,omitzero"`
	// Artifacts is the last measurement of the prepared-download directory,
	// path included: this route requires the node bearer.
	Artifacts *downloadstorage.Usage `json:"artifacts,omitempty"`
}

// ProtocolReads preserves this listener's status shape independently of the
// proxy status shape. Both workers report the shared hardware capability DTO.
func ProtocolReads(schemas huma.Registry) []workerprotocol.Operation {
	return []workerprotocol.Operation{
		hwCapabilitiesOperation(schemas),
		workerprotocol.JSONRead[statusResponse](schemas, "transcode_node", "/status", "(*internal/transcodenode.Server).handleStatus", 401, 503),
		artifactListOperation(schemas),
		outputBoundOperation(schemas),
		identifyOperation(schemas),
	}
}

func hwCapabilitiesOperation(schemas huma.Registry) workerprotocol.Operation {
	op := workerprotocol.JSONRead[playback.HWAccelInfo](schemas, "transcode_node", "/hw-capabilities", "(*internal/transcodenode.Server).handleHWCapabilities", 401, 503)
	op.Parameters = []*huma.Param{{
		Name: acceptToneMapTimeoutsHeader, In: "header", Schema: &huma.Schema{Type: huma.TypeString},
		Description: "Send 1 to accept verified routes while Vulkan checks are pending. Otherwise a missing hardware route awaiting a retry returns 503.",
	}}
	op.Responses["200"].Headers = map[string]*huma.Param{
		toneMapProbeTimeoutHeader: {
			Schema:      &huma.Schema{Type: huma.TypeString},
			Description: "Source kinds awaiting a Vulkan retry. The header may repeat or list several kinds separated by commas.",
		},
	}
	return op
}

// paramInQuery places an operation parameter in the query string.
const paramInQuery = "query"

func identifyOperation(schemas huma.Registry) workerprotocol.Operation {
	op := workerprotocol.JSONRead[IdentifyResponse](schemas, "transcode_node", nodeauth.IdentifyPath, "(*internal/transcodenode.Server).handleIdentify", 400, 401, 503)
	op.Description = "Prove this node answers at the address the core reached it on. The core sends a fresh challenge c (16 to 128 characters), signed with this node's key like any request to it; the node answers with its id and proof = hex HMAC-SHA256 under HKDF(node key, \"silo node identify v1\") over the length-prefixed challenge and node id, which only the key's holder can make. Used when a paired Mac reports its address (nodepairing)."
	op.Parameters = []*huma.Param{{Name: "c", In: paramInQuery, Required: true, Schema: &huma.Schema{Type: huma.TypeString}, Description: "The core's challenge."}}
	return op
}

func outputBoundOperation(schemas huma.Registry) workerprotocol.Operation {
	const pathParameter = "path"
	op := workerprotocol.JSONRead[outputBoundResponse](schemas, "transcode_node", "/transcode/{session_id}/output-bound", "(*internal/transcodenode.Server).handleOutputBound", 401, 404)
	op.Description = "Say whether the client of a transport this node runs is waiting on the encoder: output_bound is true while a restart replaces FFmpeg, or while FFmpeg runs (or has failed) and the client has fetched every produced segment but at most the newest. A progressive remux answers false. A transport the node does not run is 404; the read reconstructs nothing and does not count as client activity. produced is the source time the transport's growing stream holds: from where its playlist begins to where it ends, or to the position FFmpeg was started to play from while it has yet to get there. available_from_seconds in it is where the segments still on disk begin once retention has deleted earlier ones. produced is absent when the node does not know it, when FFmpeg failed, or when the playlist is complete from the start. The core calls it before it learns a bandwidth limit from a reported stall, and before it keeps a growing stream for a subtitle change at another position."
	op.Parameters = []*huma.Param{{Name: "session_id", In: pathParameter, Required: true, Schema: &huma.Schema{Type: huma.TypeString}, Description: "Transport identifier."}}
	return op
}

func artifactListOperation(schemas huma.Registry) workerprotocol.Operation {
	op := workerprotocol.JSONRead[downloadstorage.Listing](schemas, "transcode_node", "/downloads/artifacts", "(*internal/transcodenode.Server).handleListDownloadArtifacts", 401, 503)
	op.Description = "List the prepared-download directory with its measurement, including the directory path. One listing runs at a time; a second, or one the volume does not answer within 15 seconds, gets 503."
	return op
}

// ProtocolControls describes the existing worker admin commands, not native API aliases.
func ProtocolControls(schemas huma.Registry) []workerprotocol.Operation {
	reprobe := workerprotocol.JSONRead[reprobeCapabilitiesResponse](schemas, "transcode_node", "/admin/reprobe-capabilities", "(*internal/transcodenode.Server).handleReprobeCapabilities", 401, 409, 503)
	reprobe.Method = "POST"
	reprobe.RetrySafety = "non_retryable"
	reprobe.Description = "Rebuild the capability snapshot. Active jobs or probes refuse with 409; an incomplete probe retains the prior published hash. No durable replay receipt."
	return []workerprotocol.Operation{
		workerprotocol.EmptyCommand("transcode_node", "/admin/force-reload", "(*internal/transcodenode.Server).handleForceReload", "Reread configuration from the core, ask the core to revoke this node's recipes (POST /api/internal/nodes/self/revoke-recipes), and tear down active sessions. A failed revocation fails the command after the teardown. Failure can follow partial effects."),
		workerprotocol.EmptyCommand("transcode_node", "/admin/reload-config", "(*internal/transcodenode.Server).handleReloadConfig", "Reread configuration from the core without tearing down active sessions; the core calls it after an admin change to this node. No durable replay receipt."),
		reprobe,
	}
}
