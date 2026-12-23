package transcodenode

import (
	"errors"
	"net/http"
	"reflect"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/nodesource"
	"github.com/Silo-Server/silo-server/internal/workerprotocol"
	"github.com/danielgtaylor/huma/v2"
)

// A start refused by the node's own mount names the cause in
// SourceErrorHeader, so the core skips the node on a software retry.
const (
	SourceErrorHeader     = "X-Silo-Source-Error"
	MountMismatchCode     = "mount_mismatch"
	MountUnresponsiveCode = "mount_unresponsive"
)

// startSourceErrorCode is the SourceErrorHeader value for a start whose
// source failed to open, or "" when the node's mount did not cause it.
func startSourceErrorCode(err error) string {
	switch {
	case errors.Is(err, nodesource.ErrMountMismatch):
		return MountMismatchCode
	case errors.Is(err, nodesource.ErrMountUnresponsive):
		return MountUnresponsiveCode
	default:
		return ""
	}
}

// StartSourceError is the mount failure a refused start names, or nil when
// it names none: any other refusal, such as a text subtitle that a node
// reading through the core could not stage, or one from an older node.
func StartSourceError(statusCode int, code string) error {
	switch {
	case statusCode == http.StatusConflict && code == MountMismatchCode:
		return nodesource.ErrMountMismatch
	case statusCode == http.StatusServiceUnavailable && code == MountUnresponsiveCode:
		return nodesource.ErrMountUnresponsive
	default:
		return nil
	}
}

// ProtocolTranscodeStart describes the existing private start/replace command.
func ProtocolTranscodeStart(schemas huma.Registry) workerprotocol.Operation {
	const (
		listener         = "transcode_node"
		bearerClass      = "node_bearer"
		nonRetryable     = "non_retryable"
		textMedia        = "text/plain"
		jsonMedia        = "application/json"
		sessionParameter = "session_id"
		grantParameter   = "source_grant"
	)
	request := schemas.Schema(reflect.TypeFor[TranscodeStartRequest](), true, "")
	shape := schemas.Schema(reflect.TypeFor[TranscodeStartRequest](), false, "")
	shape.Required = []string{sessionParameter, grantParameter}
	shape.AdditionalProperties = true
	result := schemas.Schema(reflect.TypeFor[TranscodeStartResponse](), true, "")
	op := workerprotocol.Operation{
		Listener: listener, Method: http.MethodPost, Path: "/transcode/start", Handler: "(*internal/transcodenode.Server).handleStart", AuthClass: bearerClass, RetrySafety: nonRetryable,
		Description: "Start a process-local HLS session after input, recipe, GPU and configuration guards. Ordinary JSON decoding ignores unknown keys and defaults omitted fields; there is no decoder body limit. A same-ID start can tear down and replace an earlier session before failing, and RequireReady may move an early hardware startup failure to a safer path: under hw_accel=auto CPU decode with GPU encode, then software; otherwise the VideoToolbox software retry. No durable admission/replay receipt or automatic caller retry is implied. source_grant is required: the node exchanges it at the core (POST /api/internal/nodes/self/sources/open), runs FFmpeg on the path the core approves, never on input_path, and keeps the source open for the session's life; a source the core withdraws ends the session. With core source access the input is a loopback relay URL. A missing or refused grant returns 400, a node mount that does not show the approved revision 409, a text subtitle burn-in that cannot be staged on a node reading its source through the core 409 (libass would read the whole file through the core), a core the node cannot reach or a node mount that is not answering 503. playback_session_id, user_id, profile_id and media_file_id name the playback session the node files its session record and stream telemetry under. audiobook_files (nodes advertising transport feature audiobook_hls_v1) makes the start an audio-only HLS stream of those files, in order, as one timeline, each cut or padded with silence to its duration_seconds: the node opens each file's own source_grant (source_grant is ignored), runs in software, and confirms with audiobook_files, the number of files it runs; a node that predates the field omits it and the caller stops the job.",
		RequestBody: &huma.RequestBody{Required: true, Content: map[string]*huma.MediaType{jsonMedia: {Schema: request}}},
		Responses: map[string]*huma.Response{
			"410": {Description: "The node cannot reproduce the session’s planned keyframe playlist.", Content: map[string]*huma.MediaType{textMedia: {Schema: &huma.Schema{Type: huma.TypeString}}}},
			"202": {Description: "Started session and recipe attestations, encoded as JSON text. The existing handler omits Content-Type; net/http serves text/plain.", Content: map[string]*huma.MediaType{textMedia: {Schema: &huma.Schema{Type: huma.TypeString, Extensions: map[string]any{"contentMediaType": jsonMedia, "contentSchema": result}}}}},
		},
	}
	for _, status := range []int{400, 401, 409, 422, 500, 503} {
		op.Responses[strconv.Itoa(status)] = &huma.Response{Description: http.StatusText(status), Content: map[string]*huma.MediaType{textMedia: {Schema: &huma.Schema{Type: huma.TypeString}}}}
	}
	for _, status := range []string{"422", "503"} {
		op.Responses[status].Headers = map[string]*huma.Param{ToneMapExecutionErrorHeader: {Description: "Existing tone-map refusal code when available.", Schema: &huma.Schema{Type: huma.TypeString}}}
	}
	op.Responses["409"].Headers = map[string]*huma.Param{SourceErrorHeader: {
		Description: "The node's local mount does not show the approved revision. Changing the tone-map mode cannot help this start. Absent on any other 409, such as a text subtitle the node could not stage.",
		Schema:      &huma.Schema{Type: huma.TypeString, Enum: []any{MountMismatchCode}},
	}}
	op.Responses["503"].Headers[SourceErrorHeader] = &huma.Param{
		Description: "The node could not check its local mount. Changing the tone-map mode cannot help this start.",
		Schema:      &huma.Schema{Type: huma.TypeString, Enum: []any{MountUnresponsiveCode}},
	}
	op = withJobCapRefusal(op, "")
	op.Description += " A same-id replacement, or a start for a playback_session_id the node already runs a session or progressive remux for" + continuedJobNote
	return op
}
