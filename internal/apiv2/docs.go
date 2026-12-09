package apiv2

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"net/http"
	"reflect"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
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

var docsLicenseNotices = bytes.Join([][]byte{docsLicense, docsNotice, docsScriptLicenses}, []byte("\n"))

const (
	docsHTMLMediaType      = "text/html"
	docsScriptMediaType    = "text/javascript"
	docsTextMediaType      = "text/plain"
	docsCacheControlHeader = "Cache-Control"
	docsCachePolicy        = "no-cache"
)

const docsContentSecurityPolicy = "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'"

type docsAssetSpec struct {
	path, id, mediaType string
	tag                 EntityTag
	static              *staticAsset
}

var docsAssets = func() []docsAssetSpec {
	raw := []struct {
		path, id, mediaType string
		body                []byte
	}{
		{"/docs", "APIDocs", docsHTMLMediaType, docsHTML},
		{"/docs/init.js", "APIDocsInitializer", docsScriptMediaType, docsInitializer},
		{"/docs/swagger-ui-bundle.js", "APIDocsScript", docsScriptMediaType, docsScript},
		{"/docs/swagger-ui.css", "APIDocsStylesheet", "text/css", docsStylesheet},
		{"/docs/swagger-ui-bundle.js.LICENSE.txt", "APIDocsScriptLicenses", docsTextMediaType, docsLicenseNotices},
	}
	out := make([]docsAssetSpec, len(raw))
	for i, a := range raw {
		sum := sha256.Sum256(a.body)
		out[i] = docsAssetSpec{
			path:      a.path,
			id:        a.id,
			mediaType: a.mediaType,
			tag:       EntityTag{Opaque: hex.EncodeToString(sum[:]), Weak: true},
			static:    newStaticBytes(a.body),
		}
	}
	return out
}()

func registerAPIDocs(reg *Registry) {
	problemSchema := reg.api.OpenAPI().Components.Schemas.Schema(reflect.TypeFor[Problem](), true, "")
	for _, asset := range docsAssets {
		tag := asset.tag
		static := asset.static
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			verb := strings.ToLower(method)
			op := Operation{Operation: humaOp(method, Prefix+asset.path, verb+asset.id, "system", "Serve the bundled API documentation viewer asset."), Class: ClassPublic}
			op.Parameters = []*huma.Param{
				ifMatchOptionalParam(),
				{
					Name:        ifNoneMatchField,
					In:          paramInHeader,
					Description: "Weak or strong entity-tag list for conditional revalidation; a match answers 304 Not Modified.",
					Schema:      &huma.Schema{Type: huma.TypeString},
				},
			}
			headers := map[string]*huma.Header{
				docsCacheControlHeader: {Schema: &huma.Schema{Type: huma.TypeString, Enum: []any{docsCachePolicy}}},
				etagField:              {Description: "Weak validator derived from the bundled asset's SHA-256 digest.", Schema: &huma.Schema{Type: huma.TypeString}},
			}
			response := &huma.Response{Description: "Bundled API documentation asset", Headers: headers}
			if method == http.MethodGet {
				response.Content = map[string]*huma.MediaType{asset.mediaType: {Schema: &huma.Schema{Type: huma.TypeString}}}
			}
			op.Responses = map[string]*huma.Response{
				"200": response,
				"304": {Description: "Bundled API documentation asset unchanged", Headers: headers},
				"400": {Description: "Malformed conditional request header", Content: map[string]*huma.MediaType{problemContentType: {Schema: problemSchema}}},
				"412": {Description: "Precondition failed", Headers: map[string]*huma.Header{etagField: headers[etagField]}, Content: map[string]*huma.MediaType{problemContentType: {Schema: problemSchema}}},
			}
			RegisterRaw(reg, RawOperation{Operation: op, Protocol: "api-documentation", Reason: "The viewer serves HTML, JavaScript and CSS bytes without JSON negotiation."}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Security-Policy", docsContentSecurityPolicy)
				w.Header().Set("X-Content-Type-Options", "nosniff")
				w.Header().Set("Referrer-Policy", "no-referrer")
				matched, problem := EvaluateReadPreconditions(r.Header.Get(ifMatchField), r.Header.Get(ifNoneMatchField), tag)
				if problem != nil {
					writeProblem(w, r, problem)
					return
				}
				w.Header().Set(docsCacheControlHeader, docsCachePolicy)
				w.Header().Set(etagField, tag.String())
				if matched {
					addVaryAcceptEncoding(w.Header())
					w.WriteHeader(http.StatusNotModified)
					return
				}
				body, coding, err := static.selectEncoding(r.Header.Values("Accept-Encoding"))
				if err != nil {
					writeProblem(w, r, NewProblem(TypeInternalError, "An unexpected error occurred."))
					return
				}
				w.Header().Set("Content-Type", asset.mediaType+"; charset=utf-8")
				if coding != "" {
					w.Header().Set("Content-Encoding", coding)
					addVaryAcceptEncoding(w.Header())
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				w.WriteHeader(http.StatusOK)
				if r.Method != http.MethodHead {
					_, _ = w.Write(body) //nolint:gosec // G705: body is a compile-time embedded asset selected by Accept-Encoding
				}
			}))
		}
	}
}
