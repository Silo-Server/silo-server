package apiv2

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/branding"
)

type BrandingService interface {
	HasStorage() bool
	Load(context.Context) branding.Snapshot
	AssetRef(context.Context, branding.AssetKind) (ref, contentType string, err error)
	AssetSize(ctx context.Context, kind branding.AssetKind, ref string) (int64, error)
	AssetData(ctx context.Context, kind branding.AssetKind, ref string) ([]byte, error)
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
	// One settings read decides the version, the validators and the object;
	// a 304, 412 or stale version touches no storage.
	ref, media, err := reg.deps.Branding.AssetRef(r.Context(), assetKind)
	if err != nil {
		writeBrandingAssetError(w, r, err)
		return
	}
	version := r.URL.Query().Get("v")
	if version != "" && version != ref {
		writeProblem(w, r, NewProblem(TypeNotFound, "This branding asset version is no longer current."))
		return
	}
	tag := EntityTag{Opaque: ref}
	if matched, p := EvaluateReadPreconditions(r.Header.Get("If-Match"), r.Header.Get("If-None-Match"), tag); p != nil {
		setBrandingAssetHeaders(w, version, tag)
		w.Header().Set("Cache-Control", "no-store")
		writeProblem(w, r, p)
		return
	} else if matched {
		setBrandingAssetHeaders(w, version, tag)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	// HEAD needs only the length: a cold cache stats the object.
	var data []byte
	var size int64
	if r.Method == http.MethodHead {
		size, err = reg.deps.Branding.AssetSize(r.Context(), assetKind, ref)
	} else {
		data, err = reg.deps.Branding.AssetData(r.Context(), assetKind, ref)
		size = int64(len(data))
	}
	if err != nil {
		writeBrandingAssetError(w, r, err)
		return
	}
	setBrandingAssetHeaders(w, version, tag)
	w.Header().Set("Content-Type", media)
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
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

func (c BrandingCapabilitiesOutputBody) capabilityState() string {
	return configuredCapabilityState(c.BrandingAvailable)
}
