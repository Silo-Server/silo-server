package apiv2

import (
	"net/http"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
)

const (
	presetAvatarExp = "exp"
	mediaTypePNG    = "image/png"
)

// registerPresetAvatars mounts the bundled profile pictures. They have their
// own route because they ship in the build: getArtwork needs an asset store,
// and the Jellyfin and Audiobookshelf listeners mount its handler too.
func registerPresetAvatars(reg *Registry) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		id := "getPresetAvatar"
		if method == http.MethodHead {
			id = "headPresetAvatar"
		}
		op := humaOp(method, Prefix+"/profile-avatars/{key}", id, "profiles",
			"Read a built-in profile picture through a signed link from avatar_url or the avatar catalog. A link that is invalid or expired, or names a picture this server does not hold, is a 404.")
		text := func() *huma.Schema { return &huma.Schema{Type: huma.TypeString} }
		op.Parameters = []*huma.Param{
			{Name: fieldKey, In: paramInPath, Required: true, Description: "Preset ID and content revision.", Schema: &huma.Schema{Type: huma.TypeString, Pattern: `^farm-[a-z0-9-]+\.[0-9a-f]{32}\.png$`}},
			{Name: presetAvatarExp, In: artworkParamQuery, Required: true, Schema: &huma.Schema{Type: artworkIntegerType, Format: playbackIntegerFormat}},
			{Name: signedLinkSigParam, In: artworkParamQuery, Required: true, Schema: text()},
			{Name: ifNoneMatchField, In: paramInHeader, Schema: text()},
		}
		headers := map[string]*huma.Param{directContentLength: {Schema: text()}, etagField: {Schema: text()}, directCacheControl: {Schema: text()}, contentTypeOptions: {Schema: text()}}
		content := map[string]*huma.MediaType{}
		if method == http.MethodGet {
			content[mediaTypePNG] = &huma.MediaType{Schema: &huma.Schema{Type: huma.TypeString, Format: artworkBinaryFormat}}
		}
		op.Responses = map[string]*huma.Response{
			"200": {Description: "Image bytes (no body for HEAD)", Headers: headers, Content: content},
			"304": {Description: imageUnchangedDescription, Headers: headers},
			"400": {Description: "Malformed If-None-Match"},
			"404": {Description: "Invalid or expired link, or a picture this server does not hold"},
		}
		RegisterRaw(reg, RawOperation{Operation: Operation{Operation: op, Class: ClassPublic}, Protocol: "preset-avatar", Reason: imageProtocolReason}, http.HandlerFunc(reg.servePresetAvatar))
	}
}

func (reg *Registry) servePresetAvatar(w http.ResponseWriter, r *http.Request) {
	key, now := chi.URLParam(r, fieldKey), time.Now()
	exp, err := strconv.ParseInt(r.URL.Query().Get(presetAvatarExp), 10, 64)
	var data []byte
	ok := err == nil
	if ok {
		data, ok = reg.deps.PresetAvatars.Open(key, exp, r.URL.Query().Get(signedLinkSigParam), now)
	}
	if !ok {
		// During a rolling upgrade another replica may hold this revision.
		w.Header().Set(directCacheControl, "no-store")
		writeProblem(w, r, NewProblem(TypeNotFound, "Profile picture not found."))
		return
	}
	tag := EntityTag{Opaque: key}
	w.Header().Set(directCacheControl, artworkkey.ResponseCacheControl(key, time.Unix(exp, 0), now))
	w.Header().Set(etagField, tag.String())
	w.Header().Set(contentTypeOptions, "nosniff")
	if matched, p := EvaluateReadPreconditions("", r.Header.Get(ifNoneMatchField), tag); p != nil {
		w.Header().Set(directCacheControl, "no-store")
		writeProblem(w, r, p)
		return
	} else if matched {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", mediaTypePNG)
	w.Header().Set(directContentLength, strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data) //nolint:gosec // G705: a PNG from the build, sent as image/png with nosniff
	}
}
