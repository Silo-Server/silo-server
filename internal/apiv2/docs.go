package apiv2

import (
	"bytes"
	_ "embed"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/httpetag"
	"github.com/Silo-Server/silo-server/internal/httpstream"
)

//go:embed docsui/index.html
var docsHTML []byte

//go:embed docsui/init.js
var docsInitializer []byte

//go:embed docsui/swagger-ui-bundle.js
var docsScript []byte

//go:embed docsui/swagger-ui.css
var docsStylesheet []byte

//go:embed docsui/swagger-ui-bundle.js.LICENSE.txt
var docsScriptLicenses []byte

//go:embed docsui/LICENSE
var docsLicense []byte

//go:embed docsui/NOTICE
var docsNotice []byte

const (
	docsHTMLMediaType      = "text/html"
	docsScriptMediaType    = "text/javascript"
	docsTextMediaType      = "text/plain"
	docsCacheControlHeader = "Cache-Control"
	docsCachePolicy        = "no-cache"
)

const docsContentSecurityPolicy = "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'"

type docsAsset struct {
	path, id, mediaType string
	static              func() staticBody
}

func lazyDocsStatic(raw func() []byte) func() staticBody {
	return sync.OnceValue(func() staticBody {
		data := raw()
		return staticBody{body: httpstream.NewImmutableBody(data), tag: httpetag.WeakContentTag(data)}
	})
}

// docsAssets are the viewer's files, each named by a weak tag of its bytes,
// computed lazily on first request so idle servers never hash or fault the
// bundled viewer assets.
var docsAssets = []docsAsset{
	{"/docs", "APIDocs", docsHTMLMediaType, lazyDocsStatic(func() []byte { return docsHTML })},
	{"/docs/init.js", "APIDocsInitializer", docsScriptMediaType, lazyDocsStatic(func() []byte { return docsInitializer })},
	{"/docs/swagger-ui-bundle.js", "APIDocsScript", docsScriptMediaType, lazyDocsStatic(func() []byte { return docsScript })},
	{"/docs/swagger-ui.css", "APIDocsStylesheet", "text/css", lazyDocsStatic(func() []byte { return docsStylesheet })},
	{"/docs/swagger-ui-bundle.js.LICENSE.txt", "APIDocsScriptLicenses", docsTextMediaType, lazyDocsStatic(func() []byte {
		return bytes.Join([][]byte{docsLicense, docsNotice, docsScriptLicenses}, []byte("\n"))
	})},
}

func registerAPIDocs(reg *Registry) {
	var problemSchema *huma.Schema
	if !reg.runtimeOnly {
		problemSchema = reg.api.OpenAPI().Components.Schemas.Schema(reflect.TypeFor[Problem](), true, "")
	}
	for _, asset := range docsAssets {
		asset := asset
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			verb := strings.ToLower(method)
			op := Operation{Operation: humaOp(method, Prefix+asset.path, verb+asset.id, "system", "Serve the bundled API documentation viewer asset."), Class: ClassPublic}
			if !reg.runtimeOnly {
				op.Parameters = []*huma.Param{
					ifMatchOptionalParam(),
					{
						Name:        ifNoneMatchField,
						In:          paramInHeader,
						Description: "Entity-tag list for revalidation; a tag that weakly matches the asset answers 304 Not Modified.",
						Schema:      &huma.Schema{Type: huma.TypeString},
					},
				}
				headers := map[string]*huma.Header{
					docsCacheControlHeader: {Schema: &huma.Schema{Type: huma.TypeString, Enum: []any{docsCachePolicy}}},
					etagField:              {Description: "Weak validator derived from the bundled asset's bytes.", Schema: &huma.Schema{Type: huma.TypeString}},
				}
				response := &huma.Response{Description: "Bundled API documentation asset", Headers: headers}
				if method == http.MethodGet {
					response.Content = map[string]*huma.MediaType{asset.mediaType: {Schema: &huma.Schema{Type: huma.TypeString}}}
				}
				op.Responses = map[string]*huma.Response{
					"200": response,
					"304": {Description: "Bundled API documentation asset unchanged", Headers: headers},
					"400": {Description: "Malformed If-Match or If-None-Match", Content: map[string]*huma.MediaType{problemContentType: {Schema: problemSchema}}},
					"412": {Description: "If-Match named no tag that strongly matches the asset; only * passes a weak tag", Headers: map[string]*huma.Header{etagField: headers[etagField]}, Content: map[string]*huma.MediaType{problemContentType: {Schema: problemSchema}}},
				}
			}
			RegisterRaw(reg, RawOperation{Operation: op, Protocol: "api-documentation", Reason: "The viewer serves HTML, JavaScript and CSS bytes without JSON negotiation."}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				h := w.Header()
				h.Set("Content-Security-Policy", docsContentSecurityPolicy)
				h.Set("X-Content-Type-Options", "nosniff")
				h.Set("Referrer-Policy", "no-referrer")
				static := asset.static()
				notModified, problem := EvaluateReadPreconditions(r.Header.Get(ifMatchField), r.Header.Get(ifNoneMatchField), static.tag)
				if problem != nil {
					writeProblem(w, r, problem)
					return
				}
				h.Set(docsCacheControlHeader, docsCachePolicy)
				h.Set(etagField, static.tag.String())
				if notModified {
					httpstream.AddVary(h, "Accept-Encoding")
					w.WriteHeader(http.StatusNotModified)
					return
				}
				body, coding, err := static.encoded(r.Header.Values("Accept-Encoding"))
				if err != nil {
					writeProblem(w, r, NewProblem(TypeInternalError, "An unexpected error occurred."))
					return
				}
				h.Set("Content-Type", asset.mediaType+"; charset=utf-8")
				declareStaticEncoding(h, coding)
				h.Set("Content-Length", strconv.Itoa(len(body)))
				w.WriteHeader(http.StatusOK)
				if r.Method != http.MethodHead {
					_, _ = w.Write(body) //nolint:gosec // G705: body is a compile-time embedded asset selected by Accept-Encoding
				}
			}))
		}
	}
}
