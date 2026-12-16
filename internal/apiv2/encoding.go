package apiv2

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"

	"github.com/Silo-Server/silo-server/internal/httpstream"
)

// IdentityEncoded is the API listener's response-time compression exclusion
// for the v2 subtree: a v2 response that carries a strong ETag is served
// identity-encoded, whatever Accept-Encoding asked for. RFC 9110 8.8.1 makes
// a strong validator name the representation data, content coding included,
// so a compressed body and an identity body may not share the strong tag
// RenderETag produces from (scope, id, version) alone. Leaving strong
// validator-bearing responses uncompressed keeps one tag per version, so a
// client echoing the tag it received in If-Match or If-None-Match names the
// same version whichever coding it accepted. A request that forbids identity
// outright never reaches this point: encodingGuard answers it 406. The
// response also forbids intermediary transformations, which could otherwise
// compress the identity body and weaken the validator before a client sees it.
//
// A weak ETag (`W/"..."`) claims only semantic equivalence, which a content
// coding preserves (RFC 9110 8.8.1), so a response carrying one compresses as
// usual: capability documents, openapi.json, the settings contract and the
// docs viewer.
func IdentityEncoded(r *http.Request, h http.Header) bool {
	if !strings.HasPrefix(r.URL.Path, Prefix+"/") {
		return false
	}
	etag := strings.TrimSpace(h.Get(etagField))
	if etag == "" || strings.HasPrefix(etag, "W/") {
		return false
	}
	// Some proxy gzip filters ignore no-transform but leave an explicit
	// content coding alone. Declare identity to preserve the strong ETag.
	h.Set("Content-Encoding", codingIdentity)
	policy := strings.Join(h.Values("Cache-Control"), ", ")
	for directive := range strings.SplitSeq(policy, ",") {
		if strings.EqualFold(strings.TrimSpace(directive), "no-transform") {
			return true
		}
	}
	if policy != "" {
		policy += ", "
	}
	h.Set("Cache-Control", policy+"no-transform")
	return true
}

// encodingGuard is the request-time half of the identity rule. An operation
// whose output declares a strong ETag (guarded, conditional, create-only) is
// identity-only, and RFC 9110 12.5.3 forbids sending a coding the client
// refused: an Accept-Encoding that excludes identity (`identity;q=0`, or
// `*;q=0` without identity listed positively) is the 406 problem rather than
// an identity body the client said it cannot take. A WeakValidator operation
// compresses, so the guard lets it through and gives its 304 the Vary that
// the compressor adds only to the 200 (httpstream.AddVary).
func encodingGuard(ctx huma.Context, next func(huma.Context)) {
	if identityOnly, _ := ctx.Operation().Metadata[metaIdentityOnly].(bool); identityOnly {
		r, w := humachi.Unwrap(ctx)
		if values, present := r.Header["Accept-Encoding"]; present && identityForbidden(strings.Join(values, ",")) {
			writeProblem(w, r, NewProblem(TypeNotAcceptable,
				"This response carries a strong validator and is served identity-encoded; Accept-Encoding must not exclude identity."))
			return
		}
	}
	next(ctx)
	if weak, _ := ctx.Operation().Metadata[metaWeakValidator].(bool); weak && ctx.Status() == http.StatusNotModified {
		_, w := humachi.Unwrap(ctx)
		httpstream.AddVary(w.Header(), "Accept-Encoding")
	}
}

// codingIdentity is the content coding name RFC 9110 12.5.3 reserves for
// "no transformation".
const codingIdentity = "identity"

// staticCodings is the content-coding offer for a build-immutable body served
// under a weak ETag (openapi.json, the settings contract, the docs viewer).
// Each coding is encoded once per process and reused, so brotli's smaller
// output is worth its slower encode and is offered first.
var staticCodings = []string{"br", "zstd", "gzip"}

// staticBody is a build-immutable response body and the weak tag that names
// it in every coding.
type staticBody struct {
	body *httpstream.ImmutableBody
	tag  EntityTag
}

// encoded returns the body in the coding acceptEncoding negotiates from
// staticCodings, and that coding, "" for identity. By NegotiateCoding's rules
// a request that accepts none of them, even one refusing identity, gets
// identity; the compressor does the same rather than answering 406.
func (s staticBody) encoded(acceptEncoding []string) ([]byte, string, error) {
	coding, _ := httpstream.NegotiateCoding(acceptEncoding, staticCodings)
	data, err := s.body.Encoded(coding)
	return data, coding, err
}

// declareStaticEncoding sets the headers of a 200 carrying an encoded
// staticBody. A declared Content-Encoding keeps the listener's compressor from
// encoding the body again, so Vary is the handler's to add.
func declareStaticEncoding(h http.Header, coding string) {
	httpstream.AddVary(h, "Accept-Encoding")
	if coding != "" {
		h.Set("Content-Encoding", coding)
	}
}

// staticDocument answers a WeakValidator GET that serves doc. It evaluates
// the preconditions with EvaluateReadPreconditions, so any If-Match but "*"
// is 412; then 304 when ifNoneMatch matches doc's tag, otherwise 200 with the
// body in the coding the request negotiates. It returns the output's Status
// and Body writer.
func staticDocument(ctx context.Context, ifMatch, ifNoneMatch string, doc staticBody) (int, func(huma.Context), error) {
	notModified, problem := EvaluateReadPreconditions(ifMatch, ifNoneMatch, doc.tag)
	if problem != nil {
		return 0, nil, problem
	}
	if notModified {
		return http.StatusNotModified, func(hctx huma.Context) { hctx.SetStatus(http.StatusNotModified) }, nil
	}
	var acceptEncoding []string
	if r := requestFrom(ctx); r != nil {
		acceptEncoding = r.Header.Values("Accept-Encoding")
	}
	data, coding, err := doc.encoded(acceptEncoding)
	if err != nil {
		return 0, nil, NewProblem(TypeInternalError, "An unexpected error occurred.")
	}
	return http.StatusOK, func(hctx huma.Context) {
		_, w := humachi.Unwrap(hctx)
		declareStaticEncoding(w.Header(), coding)
		hctx.SetStatus(http.StatusOK)
		_, _ = hctx.BodyWriter().Write(data)
	}, nil
}

// identityForbidden reports whether an Accept-Encoding field value excludes
// the identity coding under RFC 9110 12.5.3: identity is acceptable unless
// it is listed with q=0, or `*` is listed with q=0 and identity is not listed
// itself. An explicit identity entry wins over the wildcard; a missing or
// empty field, or one naming only other codings, leaves identity acceptable.
func identityForbidden(acceptEncoding string) bool {
	identityQ, starQ := -1.0, -1.0
	for _, part := range strings.Split(acceptEncoding, ",") {
		fields := strings.Split(part, ";")
		coding := strings.ToLower(strings.TrimSpace(fields[0]))
		if coding != codingIdentity && coding != "*" {
			continue
		}
		q := 1.0
		for _, param := range fields[1:] {
			param = strings.TrimSpace(param)
			if len(param) > 2 && strings.EqualFold(param[:2], "q=") {
				if v, err := strconv.ParseFloat(param[2:], 64); err == nil {
					q = v
				}
			}
		}
		if coding == codingIdentity {
			identityQ = q
		} else {
			starQ = q
		}
	}
	if identityQ >= 0 {
		return identityQ == 0
	}
	return starQ == 0
}
