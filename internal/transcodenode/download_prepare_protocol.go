package transcodenode

import (
	"net/http"
	"reflect"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/downloadprepare"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/workerprotocol"
	"github.com/danielgtaylor/huma/v2"
)

// artifactIDParameter names the prepared download a request is for, and
// artifactIDPattern is the shape downloadprepare.ValidArtifactID accepts.
const (
	artifactIDParameter = "artifact_id"
	artifactIDPattern   = `^[A-Za-z0-9_-]{1,128}$`
)

// ProtocolDownloadPreparation describes the retained synchronous worker command,
// not the native download lifecycle or a durable admission endpoint.
func ProtocolDownloadPreparation(schemas huma.Registry) workerprotocol.Operation {
	const (
		listener     = "transcode_node"
		bearerClass  = "node_bearer"
		nonRetryable = "non_retryable"
		jsonMedia    = "application/json"
	)
	request := schemas.Schema(reflect.TypeFor[downloadprepare.Request](), true, "")
	shape := schemas.Schema(reflect.TypeFor[downloadprepare.Request](), false, "")
	shape.Required = []string{artifactIDParameter, "source_grant"}
	shape.AdditionalProperties = true
	shape.Properties[artifactIDParameter].Pattern = artifactIDPattern
	result := schemas.Schema(reflect.TypeFor[downloadprepare.Result](), true, "")
	op := workerprotocol.Operation{
		Listener: listener, Method: http.MethodPost, Path: "/downloads/prepare",
		Handler: "(*internal/transcodenode.Server).handleDownloadPrepare", AuthClass: bearerClass,
		RetrySafety: nonRetryable,
		Description: "Synchronously prepare or reuse a node-local MP4 under an artifact lifecycle lock. The JSON decoder reads at most 64 KiB, ignores unknown keys and uses zero values for omitted options. Source grant and GPU admission apply. Ordinary nonempty artifacts can be reused by ID alone; requested execution attestations require a matching receipt. Missing/mismatched receipts may cause replacement. Request cancellation is not proof that no artifact was published; there is no durable job admission or automatic replay guarantee. source_grant is required: the node exchanges it at the core (POST /api/internal/nodes/self/sources/open) and reads only the path the core approves, never the input path the request names, for the job's life; a source the core withdraws ends the job. A missing or refused grant returns 400, a node mount that does not show the approved revision 409, a core the node cannot reach or a node mount that is not answering 503. The execution fingerprint excludes source_grant.",
		RequestBody: &huma.RequestBody{Required: true, Content: map[string]*huma.MediaType{jsonMedia: {Schema: request}}},
		Responses: map[string]*huma.Response{
			"200": {Description: "Completed or reused node-local artifact and optional execution attestation", Content: map[string]*huma.MediaType{jsonMedia: {Schema: result}}},
		},
	}
	for _, status := range []int{400, 401, 409, 422, 500, 503} {
		op.Responses[strconv.Itoa(status)] = &huma.Response{Description: http.StatusText(status), Content: map[string]*huma.MediaType{"text/plain": {Schema: &huma.Schema{Type: huma.TypeString}}}}
	}
	for _, status := range []string{"422", "503"} {
		op.Responses[status].Headers = map[string]*huma.Param{ToneMapExecutionErrorHeader: {Description: "Bounded tone-map refusal code when available; not present on all failures.", Schema: &huma.Schema{Type: huma.TypeString}}}
	}
	op = withJobCapRefusal(op, "a request for an artifact the node is preparing or has prepared")
	op.Description += " A node that declares a prepared-download budget refuses a new preparation once its last measurement of the directory reaches it, with 503 and " + nodepool.NodeRefusalHeader + ": " + nodepool.RefusalStorageFull + "."
	return op
}

// ProtocolDownloadPreparationProgress describes the live progress read the API
// polls while its synchronous prepare request is open.
func ProtocolDownloadPreparationProgress(schemas huma.Registry) workerprotocol.Operation {
	op := workerprotocol.JSONRead[downloadprepare.Progress](schemas, "transcode_node", "/downloads/prepare/{artifact_id}/progress",
		"(*internal/transcodenode.Server).handleDownloadPrepareProgress", http.StatusBadRequest, http.StatusUnauthorized)
	op.Description = "Read the in-memory progress of a prepare attempt running on this node. An id with no encode in flight answers running=false, never 404, so callers can treat 404 as a node that predates this operation. Readings are not durable and say nothing about a completed artifact."
	op.Parameters = []*huma.Param{{Name: artifactIDParameter, In: "path", Required: true, Schema: &huma.Schema{Type: huma.TypeString, Pattern: artifactIDPattern}}}
	return op
}
