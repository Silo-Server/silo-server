package apiv2

import (
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/livetv/channellogo"
)

// TVChannelLogoService serves the logos live sources name for their
// channels (*channellogo.Service). It writes the image, or answers
// channellogo.ErrNotFound or channellogo.ErrNotReady and writes nothing.
type TVChannelLogoService interface {
	ServeLogo(w http.ResponseWriter, r *http.Request) error
}

// retryAfterHeader says when to ask for an image again.
const retryAfterHeader = "Retry-After"

// channelLogoScopeParam is the query parameter an administrator's logo URL
// carries (scope=admin).
const channelLogoScopeParam = "scope"

// registerTVChannelLogos registers the route a live channel's logo_url
// names when the logo is its source's.
func registerTVChannelLogos(reg *Registry) {
	registerTVImageRoute(reg, tvImageRoute{path: "/tv/channel-logos/{channel_id}/{digest}", idParam: "channel_id", noun: "logo",
		get: "getTVChannelLogo", head: "headTVChannelLogo", service: reg.deps.TVChannelLogos,
		summary: "A live channel's logo as its source names it, fetched and kept by the server: a WebP image with transparency kept, " +
			"fitted without distortion in a square of the size w asks for. Follow a channel's logo_url; never build this URL. " +
			"404 for a URL that is not this server's or has expired, a logo the channel no longer names (checked within half a minute), or one the server could not get: " +
			"draw the channel's monogram and do not ask again. 503 while the server is still fetching it: ask again after Retry-After, or draw the monogram. " +
			"429 past the address's budget of logo requests that cost the server something; a stored logo is never counted.",
		missing: "draw the channel's monogram",
		sizes:   "The server answers the smallest of 64, 128 and 256 at least that large, or 256. Default 256.",
		extra: []*huma.Param{{Name: channelLogoScopeParam, In: artworkParamQuery,
			Description: "admin on a URL signed for an administrator's read (a channel's live.source_logo_url); absent on a viewer's. Part of the signed URL: never add or change it.",
			Schema:      &huma.Schema{Type: huma.TypeString, Enum: []any{"admin"}}}},
	})
}

// registerTVProgramImages registers the route a program's image_url names:
// the image its guide names for it, kept as a channel's logo is, with its
// own sizes, bounds, cache and budget.
func registerTVProgramImages(reg *Registry) {
	registerTVImageRoute(reg, tvImageRoute{path: "/tv/program-images/{program_id}/{digest}", idParam: "program_id", noun: "image",
		get: "getTVProgramImage", head: "headTVProgramImage", service: reg.deps.TVProgramImages,
		summary: "The image a live channel's guide names for a program (a still or a poster), fetched and kept by the server: a WebP image " +
			"fitted without distortion within the width w asks for. Follow a program's image_url; never build this URL. " +
			"404 for a URL that is not this server's or has expired, an image the program no longer names, or one the server could not get: " +
			"draw the program without it and do not ask again. 503 while the server is still fetching it: ask again after Retry-After, or draw the program without it. " +
			"429 past the address's budget of image requests that cost the server something; a stored image is never counted.",
		missing: "draw the program without it",
		sizes:   "The server answers the smallest of 320, 640 and 1280 at least that large, or 1280. Default 640.",
	})
}

// tvImageRoute is a route that serves an image a live source or a guide
// names, which the server fetches and keeps.
type tvImageRoute struct {
	path, idParam string
	// get and head are the two methods' operation ids.
	get, head string
	noun      string
	summary   string
	// missing is what a client does without the image, and sizes which one
	// the server answers for a w.
	missing, sizes string
	extra          []*huma.Param
	// service is nil, or answers nil, while the images are not in the build.
	service func() TVChannelLogoService
}

// registerTVImageRoute registers route for GET and HEAD. The signature in
// the URL is the whole authorization, as for artwork: the URL is signed only
// in a read that showed the channel or the program to the profile, so the
// route is public to the router and costs one signature check, not a
// projection, per image.
func registerTVImageRoute(reg *Registry, route tvImageRoute) {
	text := func() *huma.Schema { return &huma.Schema{Type: huma.TypeString} }
	problem := reg.api.OpenAPI().Components.Schemas.Schema(reflect.TypeFor[Problem](), true, "")
	problemContent := map[string]*huma.MediaType{problemContentType: {Schema: problem}}
	Noun := strings.ToUpper(route.noun[:1]) + route.noun[1:]
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		id, summary := route.get, route.summary
		if method == http.MethodHead {
			id, summary = route.head, "The headers "+route.get+" would answer, with no body."
		}
		op := humaOp(method, Prefix+route.path, id, "tv", summary)
		op.Parameters = slices.Concat([]*huma.Param{
			{Name: route.idParam, In: paramInPath, Required: true, Schema: text()},
			{Name: "digest", In: paramInPath, Required: true, Description: "Stands for the " + route.noun + "'s address; not the address.", Schema: &huma.Schema{Type: huma.TypeString, Pattern: "^[0-9a-f]{32}$"}},
			{Name: signedLinkExpiryParam, In: artworkParamQuery, Required: true, Schema: &huma.Schema{Type: artworkIntegerType, Format: playbackIntegerFormat}},
			{Name: signedLinkSigParam, In: artworkParamQuery, Required: true, Schema: text()},
		}, route.extra, []*huma.Param{
			{Name: "w", In: artworkParamQuery, Description: "The size in device pixels the client draws the " + route.noun + " at, on its longest edge. " + route.sizes,
				Schema: &huma.Schema{Type: artworkIntegerType, Minimum: new(1.0)}},
			{Name: ifNoneMatchField, In: paramInHeader, Schema: text()},
			{Name: artworkRangeHeader, In: paramInHeader, Schema: text()},
		})
		headers := map[string]*huma.Param{playbackCacheControlHeader: {Schema: text()}, etagField: {Schema: text()}}
		ok := &huma.Response{Description: "The " + route.noun, Headers: headers}
		partial := &huma.Response{Description: "Part of the " + route.noun, Headers: headers}
		if method == http.MethodGet {
			ok.Content = map[string]*huma.MediaType{mediaTypeWebP: {Schema: &huma.Schema{Type: huma.TypeString, Format: artworkBinaryFormat}}}
			partial.Content = ok.Content
		}
		retryAfter := map[string]*huma.Param{retryAfterHeader: {Schema: text()}}
		op.Responses = map[string]*huma.Response{
			"200": ok,
			"206": partial,
			"304": {Description: "The " + route.noun + " has not changed"},
			"416": {Description: "The range asked for is not in the " + route.noun},
			"429": {Description: "Too many " + route.noun + " requests that cost the server something from this address; ask again after Retry-After", Headers: retryAfter, Content: problemContent},
			"404": {Description: "No such " + route.noun + " now; " + route.missing, Content: problemContent},
			"503": {Description: "The " + route.noun + " is being fetched; ask again after Retry-After", Headers: retryAfter, Content: problemContent},
		}
		// The service keeps the route's budget itself (channellogo.Budget):
		// it counts only what costs something, never a stored image. The
		// access lines are quiet: a guide page asks for dozens at once.
		RegisterRaw(reg, RawOperation{Operation: Operation{Operation: op, Class: ClassPublic, ServiceBacked: true},
			Protocol: artworkImageProtocol, QuietLog: true,
			Reason: Noun + " bytes and conditional requests bypass JSON encoding, as artwork does."},
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var service TVChannelLogoService
				if route.service != nil {
					service = route.service()
				}
				serveTVImage(w, r, service, route.noun, Noun)
			}))
	}
}

// serveTVImage answers a request for an image from its service, nil while
// the service is not in the build.
func serveTVImage(w http.ResponseWriter, r *http.Request, service TVChannelLogoService, noun, Noun string) {
	err := channellogo.ErrNotFound
	if service != nil {
		err = service.ServeLogo(w, r)
	}
	var limited *channellogo.RateLimitedError
	switch {
	case err == nil:
	case errors.As(err, &limited):
		writeProblem(w, r, NewProblem(TypeRateLimited, "Too many "+noun+" requests from this address; ask again shortly.").
			WithRetryAfter(int(limited.RetryAfter/time.Second)))
	case errors.Is(err, channellogo.ErrBadSignature):
		// A made-up or expired URL is told apart from a missing image: it
		// goes to the log at info level, with the client's address.
		if o := observationFrom(r.Context()); o != nil {
			o.quiet = false
		}
		writeProblem(w, r, NewProblem(TypeNotFound, Noun+" not found."))
	case errors.Is(err, channellogo.ErrNotReady):
		writeProblem(w, r, NewProblem(TypeDependencyUnavailable, "The "+noun+" is being fetched; ask again shortly.").WithRetryAfter(channellogo.RetryAfter))
	default:
		writeProblem(w, r, NewProblem(TypeNotFound, Noun+" not found."))
	}
}
