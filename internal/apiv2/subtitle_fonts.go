package apiv2

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/subtitlefont"
)

const (
	subtitleFontCJKPath      = "/subtitle-fonts/cjk/{region}"
	subtitleFontCacheControl = "private, max-age=604800"
	subtitleFontRegionParam  = "region"
)

// SubtitleFontsCapability reports the fonts this server can give a client that
// draws subtitle text itself but has no glyphs for it.
type SubtitleFontsCapability struct {
	Capability
	CJKRegions   []string `json:"cjk_regions" doc:"The regional forms getCJKSubtitleFont serves: SC (Simplified Chinese), TC (Traditional Chinese, Taiwan), HK (Traditional Chinese, Hong Kong), JP and KR. Empty unless state is available."`
	CJKSizeBytes int64    `json:"cjk_size_bytes" doc:"The size of the font file, the same for every region; 0 unless state is available."`
}

// SubtitleFontsCapabilityOutput is the getSubtitleFontsCapability response.
type SubtitleFontsCapabilityOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         SubtitleFontsCapability
}

func registerSubtitleFonts(reg *Registry) {
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/capabilities/subtitle-fonts", "getSubtitleFontsCapability", playbackTag,
		"Which fonts the server can give a client that draws subtitle text itself but has no glyphs for it. state is not_configured when this server has no such font installed.")), grantedCapability),
		func(context.Context, *CapabilityInput) (*SubtitleFontsCapabilityOutput, error) {
			out := &SubtitleFontsCapabilityOutput{CacheControl: cacheControlPrivateNoCache}
			out.Body = SubtitleFontsCapability{Capability: Capability{State: StateNotConfigured}, CJKRegions: []string{}}
			if reg.deps.SubtitleFonts == nil {
				return out, nil
			}
			if regions, size := reg.deps.SubtitleFonts.Available(); len(regions) > 0 {
				out.Body.State, out.Body.CJKRegions, out.Body.CJKSizeBytes = StateAvailable, regions, size
			}
			return out, nil
		})

	regions := make([]any, 0, len(subtitlefont.Regions))
	for _, region := range subtitlefont.Regions {
		regions = append(regions, region)
	}
	text := func() *huma.Param { return &huma.Param{Schema: &huma.Schema{Type: huma.TypeString}} }
	headers := map[string]*huma.Param{
		playbackContentLength: {Schema: &huma.Schema{Type: huma.TypeInteger, Format: playbackIntegerFormat}},
		directAcceptRanges:    text(), playbackLastModified: text(), playbackCacheControlHeader: text(), etagField: text(),
	}
	rangeHeaders := maps.Clone(headers)
	rangeHeaders[directContentRange] = text()
	binary := &huma.MediaType{Schema: &huma.Schema{Type: huma.TypeString, Format: playbackBinaryFormat}}
	content := map[string]*huma.MediaType{subtitlefont.CJKMediaType: binary}
	rangeContent := map[string]*huma.MediaType{subtitlefont.CJKMediaType: binary, directMultipart: binary}
	op := humaOp(http.MethodGet, Prefix+subtitleFontCJKPath, "getCJKSubtitleFont", playbackTag,
		"Read a Chinese, Japanese and Korean subtitle font: an OpenType collection whose first face draws the region's forms, for renderers that only use a collection's first face. Every region's file has the same characters. Read getSubtitleFontsCapability first.")
	op.Parameters = []*huma.Param{
		{Name: subtitleFontRegionParam, In: playbackParamPath, Required: true, Schema: &huma.Schema{Type: huma.TypeString, Enum: regions}},
		{Name: directRangeHeader, In: paramInHeader, Schema: &huma.Schema{Type: huma.TypeString}},
		{Name: directIfRange, In: paramInHeader, Schema: &huma.Schema{Type: huma.TypeString}},
		{Name: ifNoneMatchField, In: paramInHeader, Schema: &huma.Schema{Type: huma.TypeString}},
		{Name: ifMatchField, In: paramInHeader, Schema: &huma.Schema{Type: huma.TypeString}},
	}
	op.Responses = map[string]*huma.Response{
		"200": {Description: "The font file", Content: content, Headers: headers},
		"206": {Description: "Requested single or multipart byte range", Content: rangeContent, Headers: rangeHeaders},
		"304": {Description: "Font unchanged", Headers: headers},
		"404": {Description: "Unknown region, or this server has no such font"},
		"412": {Description: "Font precondition failed"},
		"416": {Description: "Requested range not satisfiable", Headers: map[string]*huma.Param{directContentRange: text()}},
	}
	RegisterRaw(reg, withRawOrigins(RawOperation{
		Operation: Operation{Operation: op, Class: ClassAuthenticated, Untimed: true},
		Protocol:  "subtitle-font",
		Reason:    "A font file is streamed bytes with range and conditional semantics.",
	}, grantedPlayback), http.HandlerFunc(reg.serveCJKSubtitleFont))
}

func (reg *Registry) serveCJKSubtitleFont(w http.ResponseWriter, r *http.Request) {
	region := chi.URLParam(r, subtitleFontRegionParam)
	if reg.deps.SubtitleFonts == nil || !slices.Contains(subtitlefont.Regions, region) {
		writeProblem(w, r, NewProblem(TypeNotFound, "This server has no such subtitle font."))
		return
	}
	font, err := reg.deps.SubtitleFonts.Open(region)
	if err != nil {
		slog.WarnContext(r.Context(), "subtitle font unavailable", "component", "apiv2", "region", region, "error", err)
		writeProblem(w, r, NewProblem(TypeNotFound, "This server has no such subtitle font."))
		return
	}
	defer func() { _ = font.Close() }()
	header := w.Header()
	header.Set("Content-Type", subtitlefont.CJKMediaType)
	header.Set(playbackCacheControlHeader, subtitleFontCacheControl)
	header.Set(etagField, fmt.Sprintf("%q", fmt.Sprintf("cjk-%s-%x-%x", region, font.Size, font.ModTime.UnixNano())))
	http.ServeContent(httpstream.NewRollingDeadlineWriter(w), r, "", font.ModTime, font)
}
