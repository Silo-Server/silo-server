package apiv2

import (
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
	"github.com/Silo-Server/silo-server/internal/streamtelemetry"
)

// registerTVLiveDelivery registers the four paths a player fetches a live
// channel from. They are raw routes: the bytes and the statuses are the
// delivery handler's (livetv.Delivery), which the server asks for on each
// request (Dependencies.TVLiveDelivery). With none in the build they answer
// 501, as every live operation does.
//
// The grant in the path is the whole authorization, so the routes are
// public to the router; the handler checks the grant, the session, the
// login session and the profile's access on every fetch. The path parameter
// is named token, which the logs redact by name.
func registerTVLiveDelivery(reg *Registry) {
	base := strings.TrimPrefix(livetv.DeliveryPrefix, Prefix) + "{" + livetv.DeliveryToken + "}"
	text := func() *huma.Schema { return &huma.Schema{Type: huma.TypeString} }
	token := &huma.Param{Name: livetv.DeliveryToken, In: paramInPath, Required: true, Description: "The session's grant, from the address the session gives: master_url, or stream_url for one with delivery direct. A bearer credential: never log it.", Schema: &huma.Schema{Type: huma.TypeString, MinLength: new(1)}}
	epoch := &huma.Param{Name: "epoch", In: paramInPath, Required: true, Description: "The packaging epoch, from the master playlist.", Schema: &huma.Schema{Type: huma.TypeString, Pattern: "^[0-9]{1,19}$"}}
	segment := &huma.Param{Name: "segment", In: paramInPath, Required: true, Description: "A segment name from the media playlist.", Schema: &huma.Schema{Type: huma.TypeString, MinLength: new(1)}}
	behind := &huma.Param{Name: livetv.HoldBackParam, In: playbackParamQuery, Description: "The hold-back in seconds that this address keeps to. The master playlist writes it: use the address as it is given.", Schema: &huma.Schema{Type: huma.TypeInteger, Minimum: new(1.0)}}
	awaited := func(name, what string) *huma.Param {
		return &huma.Param{Name: name, In: playbackParamQuery, Description: what, Schema: &huma.Schema{Type: huma.TypeInteger, Minimum: new(0.0)}}
	}
	segmentAwaited := awaited(livetv.AwaitSegmentParam, "Hold the response until the playlist includes this media sequence number, for at most a few seconds. Used with playlists that declare CAN-BLOCK-RELOAD (RFC 8216bis, 6.2.5.2).")
	partAwaited := awaited(livetv.AwaitPartParam, "Used with _HLS_msn: hold the response until the playlist includes this part of that segment, numbered from 0.")
	problem := reg.api.OpenAPI().Components.Schemas.Schema(reflect.TypeFor[Problem](), true, "")
	for _, route := range []struct {
		path, id, media, summary string
		params                   []*huma.Param
	}{
		{base + "/" + livetv.MasterName, "TVLiveMasterPlaylist", livetv.ContentTypeHLS,
			"The master playlist of a live session: one variant, the current epoch's media playlist. 503 with Retry-After while the channel is still starting; 410 tv_session_ended once the session has ended.", []*huma.Param{token}},
		{base + "/e/{epoch}/" + livetv.MediaName, "TVLiveMediaPlaylist", livetv.ContentTypeHLS,
			"The rolling media playlist of one epoch of a live session. 410 tv_epoch_retired for an epoch the server has left: load the master playlist again.", []*huma.Param{token, epoch, behind, segmentAwaited, partAwaited}},
		{base + "/e/{epoch}/{segment}", "TVLiveSegment", livetv.ContentTypeTS,
			"One segment of a live session, by the name its playlist gives. For a channel passed on as HEVC also its init files, and sound.m3u8, the playlist of its sound, whose address keeps to a hold-back as index.m3u8 does. 410 tv_epoch_retired for a segment of an epoch the server has left.", []*huma.Param{token, epoch, segment, behind}},
		{base + "/" + livetv.StreamName, "TVLiveStream", livetv.ContentTypeTS,
			"The channel's MPEG transport stream as its source sends it, for a session with delivery direct. It begins at a picture, some seconds back when the server holds them, and goes on without a length. The body ends where the stream breaks, when the player reads too slowly, and when it opens another: ask again while the session lives, and begin anew with what comes. 503 with Retry-After while there is no picture to begin with; 410 tv_session_ended once the session has ended. A request extends the session, but reading on does not: send heartbeats.", []*huma.Param{token}},
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			id, summary := "get"+route.id, route.summary
			if method == http.MethodHead {
				id, summary = "head"+route.id, "The headers getTVLive"+strings.TrimPrefix(route.id, "TVLive")+" would answer, with no body. Checked and counted as a fetch is."
				if route.id == "TVLiveStream" {
					summary = "Whether getTVLiveStream would be let through, with no body: 200 says nothing of a picture, which getTVLiveStream waits for. Checked and counted as a fetch is, and takes the stream from nobody."
				}
			}
			op := humaOp(method, Prefix+route.path, id, "tv", summary)
			op.Parameters = route.params
			headers := map[string]*huma.Param{playbackCacheControlHeader: {Schema: text()}, playbackContentLength: {Schema: &huma.Schema{Type: huma.TypeInteger, Format: playbackIntegerFormat}}}
			content := map[string]*huma.MediaType{}
			if method == http.MethodGet {
				content[route.media] = &huma.MediaType{Schema: &huma.Schema{Type: huma.TypeString, Format: playbackBinaryFormat}}
			}
			op.Responses = map[string]*huma.Response{
				"200": {Description: "Playlist text or segment bytes (no body for HEAD)", Headers: headers, Content: content},
			}
			for status, description := range map[int]string{
				http.StatusNotFound:           "The grant or the segment name is unknown",
				http.StatusGone:               "tv_session_ended: the session or the ingest ended. tv_epoch_retired: the epoch was left; load the master playlist again",
				http.StatusNotImplemented:     "This server has no live channels",
				http.StatusServiceUnavailable: "The channel is still starting, the access check could not be made just now, or the server that holds the channel could not be reached; Retry-After says when to ask again",
			} {
				op.Responses[strconv.Itoa(status)] = &huma.Response{Description: description, Content: map[string]*huma.MediaType{problemContentType: {Schema: problem}}}
			}
			RegisterRaw(reg, RawOperation{Operation: Operation{Operation: op, Class: ClassPublic, ServiceBacked: true, Untimed: true}, Protocol: protocolHLS,
				Reason: "Grant-authorized playlists and transport stream segments are streamed as packaged, without JSON buffering."},
				http.HandlerFunc(reg.serveTVLiveDelivery))
		}
	}
}

// serveTVLiveDelivery hands a delivery request that passes TVLiveFetch to the
// delivery handler, here or on the server that holds the channel, and gives a
// refusal the handler named (livetv.DeliveryRefusalHeader) its problem
// document.
func (reg *Registry) serveTVLiveDelivery(w http.ResponseWriter, r *http.Request) {
	var delivery http.Handler
	if reg.deps.TVLiveDelivery != nil {
		delivery = reg.deps.TVLiveDelivery()
	}
	if delivery == nil {
		writeProblem(deliveryCached{w}, r, CapabilityProblem(StateUnsupported, liveDomain))
		return
	}
	var viewerSessionID string
	if reg.deps.TVLiveFetch != nil {
		sessionID, wait, err := reg.deps.TVLiveFetch(r)
		switch {
		case err != nil:
			writeProblem(deliveryCached{w}, r, tvLiveDeliveryProblem(livetv.RefusalNotFound))
			return
		case wait > 0:
			// 503, which players ask again after, where they stop at a 429.
			writeProblem(deliveryCached{w}, r, tvLiveDeliveryProblem(livetv.RefusalBusy).WithRetryAfter(ratelimit.RetryAfterSeconds(wait)))
			return
		}
		// The sound playlist shares the segment route. Check the decoded
		// path, as the delivery handler does, so escaped names agree too.
		if r.Method == http.MethodGet && !strings.HasSuffix(r.URL.Path, ".m3u8") {
			viewerSessionID = sessionID
		}
	}
	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := &tvLiveDeliveryWriter{ResponseWriter: w, request: r, viewerSessionID: viewerSessionID}
		if !reg.forwardLive(deliveryCached{out}, r) {
			delivery.ServeHTTP(out, r)
		}
	})
	observe := reg.deps.ObserveTVLiveSegment
	if strings.HasSuffix(r.URL.Path, "/"+livetv.StreamName) && !strings.Contains(r.URL.Path, "/e/") {
		observe = reg.deps.ObserveTVLiveStream
	}
	if viewerSessionID != "" && observe != nil {
		handler = observe(handler)
	}
	handler.ServeHTTP(w, r)
}

// tvLiveDeliveryWriter attaches successful segment responses to the viewer's
// session and writes a problem document for a named delivery refusal.
type tvLiveDeliveryWriter struct {
	http.ResponseWriter
	request         *http.Request
	viewerSessionID string
	wrote           bool
}

func (w *tvLiveDeliveryWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *tvLiveDeliveryWriter) WriteHeader(status int) {
	if w.wrote {
		return
	}
	w.wrote = true
	// The grant names the session, but only the owner's successful response
	// confirms access. Never attribute a refusal or range error to playback.
	if w.viewerSessionID != "" && (status == http.StatusOK || status == http.StatusPartialContent) {
		streamtelemetry.Attach(w.request.Context(), streamtelemetry.Attachment{SessionID: w.viewerSessionID})
	}
	refusal := w.Header().Get(livetv.DeliveryRefusalHeader)
	w.Header().Del(livetv.DeliveryRefusalHeader)
	problem := tvLiveDeliveryProblem(refusal)
	if status < http.StatusBadRequest || problem == nil {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	// The problem writer sets its own caching header; a delivery answer keeps
	// the delivery one, refusals included.
	writeProblem(deliveryCached{w.ResponseWriter}, w.request, problem)
}

// deliveryCached sends every answer with the delivery paths' Cache-Control.
type deliveryCached struct{ http.ResponseWriter }

func (w deliveryCached) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w deliveryCached) WriteHeader(status int) {
	w.Header().Set(playbackCacheControlHeader, livetv.DeliveryCache)
	w.ResponseWriter.WriteHeader(status)
}

func (w *tvLiveDeliveryWriter) Write(body []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(body)
}

// ReadFrom keeps the fast path of a segment sent from a file: without it
// this writer would hide the connection's own, and every segment would be
// copied through a buffer.
func (w *tvLiveDeliveryWriter) ReadFrom(r io.Reader) (int64, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	if from, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		return from.ReadFrom(r)
	}
	// Hide this method from io.Copy, which would call it again.
	return io.Copy(struct{ io.Writer }{w.ResponseWriter}, r)
}

// tvLiveDeliveryProblem is the problem a named refusal is answered with; nil
// for a name it does not know, which goes out as the handler wrote it.
func tvLiveDeliveryProblem(refusal string) *Problem {
	switch refusal {
	case livetv.RefusalEpochRetired:
		return NewProblem(TypeTVEpochRetired, "This part of the stream is gone; load the master playlist again.")
	case livetv.RefusalSessionEnded:
		return NewProblem(TypeTVSessionEnded, "The live session has ended.")
	case livetv.RefusalStarting:
		return NewProblem(TypeDependencyUnavailable, "The channel is still starting.")
	case livetv.RefusalCheckUnavailable:
		return NewProblem(TypeDependencyUnavailable, "The stream could not be checked just now; ask again.")
	case livetv.RefusalBusy:
		return NewProblem(TypeDependencyUnavailable, "This session is making as many requests as it may; ask again shortly.")
	case livetv.RefusalNotFound:
		return NewProblem(TypeNotFound, "Not found.")
	}
	return nil
}
