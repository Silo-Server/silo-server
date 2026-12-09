package apiv2

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/branding"
)

type BrandingService interface {
	HasStorage() bool
	Load(context.Context) branding.Snapshot
	GetAsset(context.Context, branding.AssetKind) ([]byte, string, string, error)
}

type brandingAssetMetaReader interface {
	AssetRef(context.Context, branding.AssetKind) (ref, contentType string, err error)
	StatAsset(context.Context, branding.AssetKind) (size int64, contentType, ref string, err error)
}
type BrandingConfiguration struct {
	ServerName       string `json:"server_name"`
	LoginSubtitle    string `json:"login_subtitle"`
	AccentColor      string `json:"accent_color,omitempty"`
	WordmarkURL      string `json:"wordmark_url,omitempty" format:"uri-reference"`
	MarkURL          string `json:"mark_url,omitempty" format:"uri-reference"`
	FaviconURL       string `json:"favicon_url,omitempty" format:"uri-reference"`
	LoginBgURL       string `json:"login_bg_url,omitempty" format:"uri-reference"`
	StorageAvailable bool   `json:"storage_available"`
}
type BrandingOutput struct{ Body BrandingConfiguration }
type BrandingCapabilitiesOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         BrandingCapabilitiesOutputBody
}

type BrandingCapabilitiesOutputBody struct {
	Capability
	BrandingAvailable bool `json:"branding_available"`
	StorageAvailable  bool `json:"storage_available"`
}

func brandingAssetURL(snap branding.Snapshot, kind branding.AssetKind) string {
	ref := snap.AssetRef(kind)
	if ref == "" {
		return ""
	}
	return Prefix + "/branding/assets/" + string(kind) + "?v=" + url.QueryEscape(ref)
}
func registerBranding(reg *Registry) {
	op := func(path, id, summary string) Operation {
		return Operation{Operation: humaOp(http.MethodGet, Prefix+path, id, "branding", summary), Class: ClassPublic, ServiceBacked: true}
	}
	Register(reg, op("/theme/capabilities", "getBrandingCapabilities", "Discover public branding and asset storage availability."), func(_ context.Context, _ *CapabilityInput) (*BrandingCapabilitiesOutput, error) {
		out := new(BrandingCapabilitiesOutput)
		out.Body.BrandingAvailable = reg.deps.Branding != nil
		out.Body.StorageAvailable = reg.deps.Branding != nil && reg.deps.Branding.HasStorage()
		return out, nil
	})
	Register(reg, op("/theme/branding", "getBranding", "Read public pre-login branding."), func(ctx context.Context, _ *struct{}) (*BrandingOutput, error) {
		snap := branding.Snapshot{ServerName: branding.DefaultServerName, LoginSubtitle: branding.DefaultLoginSubtitle}
		storage := false
		if reg.deps.Branding != nil {
			snap = reg.deps.Branding.Load(ctx)
			storage = reg.deps.Branding.HasStorage()
		}
		return &BrandingOutput{Body: BrandingConfiguration{ServerName: snap.ServerName, LoginSubtitle: snap.LoginSubtitle, AccentColor: snap.AccentColor, WordmarkURL: brandingAssetURL(snap, branding.KindWordmark), MarkURL: brandingAssetURL(snap, branding.KindMark), FaviconURL: brandingAssetURL(snap, branding.KindFavicon), LoginBgURL: brandingAssetURL(snap, branding.KindLoginBg), StorageAvailable: storage}}, nil
	})
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		id := "getBrandingAsset"
		if method == http.MethodHead {
			id = "headBrandingAsset"
		}
		raw := op("/branding/assets/{kind}", id, "Read a public branding image with content-version validation.")
		raw.Method = method
		// The light logo kinds stay readable here although v2 neither uploads
		// nor advertises them: the frozen v1 branding response mints their URLs
		// in this namespace, and v1 can still upload them.
		raw.Parameters = []*huma.Param{
			{Name: "kind", In: "path", Required: true, Schema: &huma.Schema{Type: "string", Enum: []any{"wordmark", "wordmark_light", "mark", "mark_light", "favicon", "login_bg"}}},
			{Name: "v", In: "query", Schema: &huma.Schema{Type: "string"}, Description: "Content reference returned by branding discovery; a stale reference returns 404."},
			{Name: "If-Match", In: "header", Schema: &huma.Schema{Type: "string"}},
			{Name: "If-None-Match", In: "header", Schema: &huma.Schema{Type: "string"}},
		}
		headers := map[string]*huma.Param{"Content-Length": {Schema: &huma.Schema{Type: "string"}}, "ETag": {Schema: &huma.Schema{Type: "string"}}, "Cache-Control": {Schema: &huma.Schema{Type: "string"}}, "Content-Security-Policy": {Schema: &huma.Schema{Type: "string"}}, "X-Content-Type-Options": {Schema: &huma.Schema{Type: "string"}}}
		content := map[string]*huma.MediaType{}
		if method == http.MethodGet {
			for _, media := range []string{"image/png", "image/webp", "image/svg+xml", "image/x-icon", "application/octet-stream"} {
				content[media] = &huma.MediaType{Schema: &huma.Schema{Type: "string", Format: "binary"}}
			}
		}
		raw.Responses = map[string]*huma.Response{
			"200": {Description: "Branding image bytes (no body for HEAD)", Headers: headers, Content: content},
			"304": {Description: "Image unchanged", Headers: headers},
			"404": {Description: "Unknown, absent, or stale asset"},
			"412": {Description: "Image precondition failed"},
			"500": {Description: "Asset could not be read"},
		}
		RegisterRaw(reg, RawOperation{Operation: raw, Protocol: "branding-image", Reason: "Image bytes and HEAD/conditional HTTP semantics bypass JSON encoding."}, http.HandlerFunc(reg.serveBrandingAsset))
	}
}
func (reg *Registry) serveBrandingAsset(w http.ResponseWriter, r *http.Request) {
	kind := chi.URLParam(r, "kind")
	if !branding.IsValidKind(kind) {
		writeProblem(w, r, NewProblem(TypeNotFound, "Unknown branding asset."))
		return
	}
	if reg.deps.Branding == nil {
		writeProblem(w, r, unavailable("branding assets"))
		return
	}
	assetKind := branding.AssetKind(kind)
	version := r.URL.Query().Get("v")

	if meta, ok := reg.deps.Branding.(brandingAssetMetaReader); ok {
		reg.serveBrandingAssetWithMeta(w, r, meta, assetKind, version)
		return
	}

	data, media, ref, err := reg.deps.Branding.GetAsset(r.Context(), assetKind)
	if err != nil {
		writeBrandingAssetError(w, r, err)
		return
	}
	if evalBrandingVersionAndPreconditions(w, r, version, ref) {
		return
	}
	writeBrandingAssetResponse(w, r, version, ref, media, data)
}

func (reg *Registry) serveBrandingAssetWithMeta(w http.ResponseWriter, r *http.Request, meta brandingAssetMetaReader, assetKind branding.AssetKind, version string) {
	ref, _, err := meta.AssetRef(r.Context(), assetKind)
	if err != nil {
		writeBrandingAssetError(w, r, err)
		return
	}
	if evalBrandingVersionAndPreconditions(w, r, version, ref) {
		return
	}
	if r.Method == http.MethodHead {
		size, media, statRef, err := meta.StatAsset(r.Context(), assetKind)
		if err != nil {
			writeBrandingAssetError(w, r, err)
			return
		}
		if statRef != ref && evalBrandingVersionAndPreconditions(w, r, version, statRef) {
			return
		}
		setBrandingAssetHeaders(w, version, EntityTag{Opaque: statRef})
		w.Header().Set("Content-Type", media)
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		w.WriteHeader(http.StatusOK)
		return
	}
	data, media, getRef, err := reg.deps.Branding.GetAsset(r.Context(), assetKind)
	if err != nil {
		writeBrandingAssetError(w, r, err)
		return
	}
	if getRef != ref && evalBrandingVersionAndPreconditions(w, r, version, getRef) {
		return
	}
	writeBrandingAssetResponse(w, r, version, getRef, media, data)
}

func writeBrandingAssetResponse(w http.ResponseWriter, r *http.Request, version, ref, media string, data []byte) {
	setBrandingAssetHeaders(w, version, EntityTag{Opaque: ref})
	w.Header().Set("Content-Type", media)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		// Stored branding images are hardened with nosniff and
		// branding.AssetContentSecurityPolicy (sandboxed opaque origin).
		_, _ = w.Write(data) //nolint:gosec // G705: see above
	}
}

func writeBrandingAssetError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, branding.ErrAssetNotConfigured):
		writeProblem(w, r, NewProblem(TypeNotFound, "No custom branding asset configured."))
	case errors.Is(err, branding.ErrStorageUnavailable):
		writeProblem(w, r, unavailable("branding assets"))
	default:
		writeProblem(w, r, serviceProblem(err))
	}
}

func setBrandingAssetHeaders(w http.ResponseWriter, version string, tag EntityTag) {
	// Immutable caching is safe only for an exact content-version request.
	w.Header().Set("Cache-Control", "public, no-cache")
	if version != "" {
		w.Header().Set("Cache-Control", artworkkey.CacheMonth)
	}
	w.Header().Set("ETag", tag.String())
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", branding.AssetContentSecurityPolicy)
}

func evalBrandingVersionAndPreconditions(w http.ResponseWriter, r *http.Request, version, ref string) bool {
	if version != "" && version != ref {
		writeProblem(w, r, NewProblem(TypeNotFound, "This branding asset version is no longer current."))
		return true
	}
	tag := EntityTag{Opaque: ref}
	ifMatch := joinHeaderValues(r.Header, "If-Match")
	ifNoneMatch := joinHeaderValues(r.Header, "If-None-Match")
	if matched, p := EvaluateReadPreconditions(ifMatch, ifNoneMatch, tag); p != nil {
		setBrandingAssetHeaders(w, version, tag)
		w.Header().Set("Cache-Control", "no-store")
		writeProblem(w, r, p)
		return true
	} else if matched {
		setBrandingAssetHeaders(w, version, tag)
		w.WriteHeader(http.StatusNotModified)
		return true
	}
	return false
}

func joinHeaderValues(h http.Header, name string) string {
	var parts []string
	for _, v := range h.Values(name) {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	return strings.Join(parts, ", ")
}

func (c BrandingCapabilitiesOutputBody) capabilityState() string {
	return configuredCapabilityState(c.BrandingAvailable)
}
