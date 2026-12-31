package apiv2

import (
	"context"
	"net/http"
	"sync"

	"github.com/danielgtaylor/huma/v2"

	contracts "github.com/Silo-Server/silo-server/contracts/api/v2"
	"github.com/Silo-Server/silo-server/internal/httpstream"
)

const openAPICachePolicy = "public, max-age=300"

// openAPIDocument is the committed artifact under a weak tag carrying the
// digest /api/v2/system/info reports. Built lazily so idle servers never hash
// or fault the embedded OpenAPI bytes.
var openAPIDocument = sync.OnceValue(func() staticBody {
	return staticBody{
		body: httpstream.NewImmutableBody(contracts.OpenAPI),
		tag:  EntityTag{Opaque: contractDigest(), Weak: true},
	}
})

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
	// addressed by its digest (a weak ETag, so it can go out compressed). A
	// short public freshness window lets a proxy or a client library absorb
	// repeated fetches without a new deploy staying invisible for more than
	// five minutes; the ETag then makes a revalidation a 304-sized exchange.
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
	doc := openAPIDocument()
	status, body, err := staticDocument(ctx, in.IfMatch, in.IfNoneMatch, doc)
	if err != nil {
		return nil, err
	}
	return &OpenAPIDocumentOutput{
		Status:       status,
		ContentType:  mediaTypeJSON,
		CacheControl: openAPICachePolicy,
		ETag:         doc.tag.String(),
		Body:         body,
	}, nil
}
