package transcodenode

import (
	"net/http"
	"reflect"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/worker"
	"github.com/Silo-Server/silo-server/internal/workerprotocol"
)

// ProtocolLive describes the private API to transcode node hop only.
func ProtocolLive(schemas huma.Registry) []workerprotocol.Operation {
	const (
		listener      = "transcode_node"
		pathParameter = "path"
		binaryFormat  = "binary"
		nonRetryable  = "non_retryable"
	)
	const handler = "(*internal/transcodenode.Server)."
	job := &huma.Param{Name: "job_id", In: pathParameter, Required: true, Schema: &huma.Schema{Type: huma.TypeString}}
	number := func(name string) *huma.Param {
		return &huma.Param{Name: name, In: paramInQuery, Required: true, Schema: &huma.Schema{Type: huma.TypeInteger}}
	}
	binary := &huma.MediaType{Schema: &huma.Schema{Type: huma.TypeString, Format: binaryFormat}}
	start := workerprotocol.JSONRead[worker.Started](schemas, listener, "/live/start", handler+"handleLiveStart", 400, 401, 503)
	start.Method, start.RetrySafety = http.MethodPost, nonRetryable
	start.Description = "Start one shared live rendition on this worker. Window uses nanoseconds and Budget uses bytes. The worker allocates the job ID. Only the API opens the source."
	start.RequestBody = &huma.RequestBody{Required: true, Content: map[string]*huma.MediaType{"application/json": {Schema: schemas.Schema(reflect.TypeFor[worker.StartRequest](), true, "")}}}
	feed := workerprotocol.JSONRead[worker.Progress](schemas, listener, "/live/{job_id}/feed", handler+"handleLiveFeed", 400, 401, 409, 410)
	feed.Method, feed.RetrySafety = http.MethodPost, nonRetryable
	feed.Description = "Supply up to 5000 MPEG-TS packets or an empty heartbeat. Sequence numbers start at zero. Each accepted batch renews the 15 second input lease and reports the current rendition state."
	feed.Parameters = []*huma.Param{job, number("seq"), number("budget")}
	feed.RequestBody = &huma.RequestBody{Content: map[string]*huma.MediaType{"application/octet-stream": binary}}
	playlist := workerprotocol.JSONRead[livetv.Playlist](schemas, listener, "/live/{job_id}/playlist", handler+"handleLivePlaylist", 400, 401, 404, 410, 503)
	playlist.Description = "Read a media playlist for one epoch and the viewer's rewind window in nanoseconds."
	playlist.Parameters = []*huma.Param{job, number("epoch"), number("window")}
	segment := workerprotocol.Operation{Listener: listener, Path: "/live/{job_id}/segment", Method: http.MethodGet, Handler: handler + "handleLiveSegment", AuthClass: start.AuthClass, Description: "Stream an existing segment from the current epoch, or the init file its MP4 segments are read after.", Responses: map[string]*huma.Response{}}
	segment.Parameters = []*huma.Param{job, number("epoch"), {Name: "name", In: paramInQuery, Required: true, Schema: &huma.Schema{Type: huma.TypeString}}, {Name: "Range", In: "header", Schema: &huma.Schema{Type: huma.TypeString}}}
	for _, code := range []string{"200", "206"} {
		segment.Responses[code] = &huma.Response{Description: "Segment bytes", Content: map[string]*huma.MediaType{livetv.ContentTypeTS: binary, livetv.ContentTypeMP4: binary}}
	}
	for _, code := range []string{"400", "401", "404", "410", "416", "503"} {
		segment.Responses[code] = &huma.Response{Description: "Segment unavailable or invalid request"}
	}
	stop := workerprotocol.EmptyCommand(listener, "/live/{job_id}", handler+"handleLiveStop", "Stop a live job and wait for its slot to be released. An absent job also returns 204.")
	stop.Method = http.MethodDelete
	delete(stop.Responses, "500")
	return []workerprotocol.Operation{withJobCapRefusal(start, ""), feed, playlist, segment, stop}
}
