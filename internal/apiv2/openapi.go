package apiv2

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	contracts "github.com/Silo-Server/silo-server/contracts/api/v2"
)

const openAPICachePolicy = "public, max-age=300"

var (
	openAPIAsset = newStaticBytes(contracts.OpenAPI)
	openAPITag   = EntityTag{Opaque: contractDigest, Weak: true}
)

// OpenAPIDocumentInput binds optional RFC 9110 read preconditions for
// getOpenAPIDocument.
type OpenAPIDocumentInput struct {
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
}

// OpenAPIDocumentOutput is the getOpenAPIDocument response: the committed
// artifact, byte for byte once decoded. The body is written by hand (Body is
// a writer callback) so nothing re-encodes the JSON; the digest a client
// computes over the decoded bytes equals the one /api/v2/system/info reports.
type OpenAPIDocumentOutput struct {
	Status      int
	ContentType string `header:"Content-Type"`
	// The document is public, identical for every caller of one build, and
	// addressed by a weak ETag carrying its SHA-256 digest. Weak validation
	// lets responses transfer compressed (br/zstd/gzip) while conditional
	// requests revalidate to a bodyless 304.
	CacheControl string `header:"Cache-Control"`
	ETag         string `header:"ETag"`
	Body         func(huma.Context)
}

// registerOpenAPIDocument registers the artifact route as an ordinary v2
// operation (tag system, getOpenAPIDocument) rather than as a manual-registry
// entry: it is a plain GET with a fixed JSON body, so it belongs in the
// artifact it serves, and every gate, negotiation and header rule of the
// listener applies to it unchanged.
func registerOpenAPIDocument(reg *Registry) {
	op := Operation{
		Operation: humaOp(http.MethodGet, Prefix+"/openapi.json", "getOpenAPIDocument", "system",
			"Get the committed OpenAPI document this server was built from."),
		Class:         ClassPublic,
		Conditional:   true,
		WeakValidator: true,
	}
	op.Responses = map[string]*huma.Response{
		"200": {
			Description: "The OpenAPI 3.1 document, exactly the committed contracts/api/v2/openapi.json bytes.",
			Content: map[string]*huma.MediaType{
				mediaTypeJSON: {Schema: &huma.Schema{
					Type:                 "object",
					Description:          "An OpenAPI 3.1 document. Its members are fixed by the OpenAPI specification, not by this contract.",
					AdditionalProperties: true,
					Extensions:           map[string]any{extExtensionBag: "openapi-document"},
				}},
			},
		},
	}
	Register(reg, op, getOpenAPIDocument)
}

func getOpenAPIDocument(ctx context.Context, in *OpenAPIDocumentInput) (*OpenAPIDocumentOutput, error) {
	matched, problem := EvaluateReadPreconditions(in.IfMatch, in.IfNoneMatch, openAPITag)
	if problem != nil {
		return nil, problem
	}
	if matched {
		out := &OpenAPIDocumentOutput{
			CacheControl: openAPICachePolicy,
			Body: func(hctx huma.Context) {
				hctx.SetStatus(http.StatusNotModified)
			},
		}
		return NotModified(out, openAPITag), nil
	}
	body, coding, err := openAPIAsset.selectEncoding(acceptEncodingFrom(ctx))
	if err != nil {
		return nil, NewProblem(TypeInternalError, "An unexpected error occurred.")
	}
	return &OpenAPIDocumentOutput{
		Status:       http.StatusOK,
		ContentType:  mediaTypeJSON,
		CacheControl: openAPICachePolicy,
		ETag:         openAPITag.String(),
		Body: func(hctx huma.Context) {
			if coding != "" {
				hctx.SetHeader("Content-Encoding", coding)
				hctx.SetHeader("Vary", "Accept-Encoding")
			}
			hctx.SetStatus(http.StatusOK)
			_, _ = hctx.BodyWriter().Write(body)
		},
	}, nil
}
