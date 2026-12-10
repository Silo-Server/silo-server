package apiv2

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/artworkserve"
	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/blobstore"
)

const (
	artworkParamQuery   = "query"
	artworkRangeHeader  = "Range"
	artworkIntegerType  = "integer"
	artworkBinaryFormat = "binary"
	// artworkImageProtocol names the raw protocol of routes that answer with
	// image bytes.
	artworkImageProtocol = "artwork-image"
	// artworkImageMediaType is the media type artwork answers document.
	artworkImageMediaType = "image/*"
)

// ArtworkRepairService queues the repair of missing artwork revisions. It is
// the repair seam every artwork route shares (artworkserve.Repairer).
type ArtworkRepairService = artworkserve.Repairer

// artworkErrors renders the serving package's refusals as problems.
var artworkErrors = artworkserve.Errors{
	NotFound: func(w http.ResponseWriter, r *http.Request) {
		writeProblem(w, r, NewProblem(TypeNotFound, "Artwork not found."))
	},
	Unavailable: func(w http.ResponseWriter, r *http.Request) {
		writeProblem(w, r, unavailable("artwork storage"))
	},
}

// NewArtworkHandler shares the signed asset protocol with secondary listeners.
// It serves only artwork bytes; it does not mount native business operations.
func NewArtworkHandler(store blobstore.Store, signer *artworkurl.Signer, repair ArtworkRepairService) http.Handler {
	reg := &Registry{deps: Dependencies{ArtworkStore: store, ArtworkSigner: signer, ArtworkRepair: repair}}
	return http.HandlerFunc(reg.serveArtwork)
}

func registerArtwork(reg *Registry) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		id := "getArtwork"
		if method == http.MethodHead {
			id = "headArtwork"
		}
		op := Operation{Operation: humaOp(method, Prefix+"/artwork/{key}", id, "artwork", "Read cached artwork."), Class: ClassPublic, ServiceBacked: true}
		op.Parameters = []*huma.Param{
			{Name: fieldKey, In: paramInPath, Required: true, Description: "Logical artwork key including its nested path.", Schema: &huma.Schema{Type: huma.TypeString}},
			{Name: "exp", In: artworkParamQuery, Required: true, Schema: &huma.Schema{Type: artworkIntegerType, Format: "int64"}},
			{Name: "sig", In: artworkParamQuery, Required: true, Schema: &huma.Schema{Type: huma.TypeString}},
			{Name: ifNoneMatchField, In: paramInHeader, Schema: &huma.Schema{Type: huma.TypeString}},
			{Name: artworkRangeHeader, In: paramInHeader, Schema: &huma.Schema{Type: huma.TypeString}},
		}
		responses := map[string]*huma.Response{"200": {Description: "Artwork bytes"}, "206": {Description: "Partial artwork bytes"}, "304": {Description: "Artwork not modified"}, "404": {Description: "Artwork not found"}, "503": {Description: "Artwork storage unavailable"}}
		if method == http.MethodGet {
			responses["200"].Content = map[string]*huma.MediaType{artworkImageMediaType: {Schema: &huma.Schema{Type: huma.TypeString, Format: artworkBinaryFormat}}}
			responses["206"].Content = responses["200"].Content
		}
		op.Responses = responses
		RegisterRaw(reg, RawOperation{Operation: op, WildcardParam: fieldKey, Protocol: artworkImageProtocol, Reason: "Artwork bytes and range semantics bypass JSON encoding."}, http.HandlerFunc(reg.serveArtwork))
	}
}

func (reg *Registry) serveArtwork(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, Prefix+"/artwork/")
	if reg.deps.ArtworkStore == nil || reg.deps.ArtworkSigner == nil {
		writeProblem(w, r, NewProblem(TypeNotFound, "Artwork not found."))
		return
	}
	exp, err := strconv.ParseInt(r.URL.Query().Get("exp"), 10, 64)
	if err != nil {
		writeProblem(w, r, NewProblem(TypeNotFound, "Artwork not found."))
		return
	}
	if err := reg.deps.ArtworkSigner.Verify(key, exp, r.URL.Query().Get("sig"), time.Now()); err != nil {
		writeProblem(w, r, NewProblem(TypeNotFound, "Artwork not found."))
		return
	}
	// Backups, diagnostic bundles, and job artifacts can share a root with
	// artwork; Serve never serves them, whatever signs their key.
	artworkserve.Serve(w, r, reg.deps.ArtworkStore, reg.deps.ArtworkRepair, key, func() string {
		return artworkkey.ResponseCacheControl(key, time.Unix(exp, 0), time.Now())
	}, artworkErrors)
}
