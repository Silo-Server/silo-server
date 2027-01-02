package handlers

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// A channel's logo is stored, checked and served as collection artwork is
// (collection_artwork.go): the upload is decoded by the image library, which
// refuses what is not an image, re-encoded as WebP with its metadata
// stripped, and written under a key revisioned by its content, with a
// resized variant beside the original. The key lives in
// tv_channels.artwork_ref. It is served by the signed artwork route like
// every other image, never by a route of its own.
const (
	// tvChannelImagePrefix is the storage namespace of channel images:
	// tv-channel-images/{channel id}/logo/{variant}.{revision}.webp.
	tvChannelImagePrefix = "tv-channel-images"
	tvChannelLogoKind    = "logo"
	// TVChannelLogoMaxBytes is the largest logo upload accepted.
	TVChannelLogoMaxBytes = collectionImageMaxBytes
)

// tvChannelLogoTypes are the formats a logo upload may be, as its bytes say.
var tvChannelLogoTypes = []string{"image/jpeg", "image/png", "image/webp"}

// tvChannelLogoWidths are the resized variants stored beside an original
// logo. A channel tile is small on every client, so viewers are given the one
// variant; the original is kept for a later, larger one.
var tvChannelLogoWidths = []int{300}

// tvChannelImage is one of the images an administrator can upload for a
// channel. Each is stored in its own directory under the channel's, so
// replacing one never touches the other.
type tvChannelImage struct {
	kind   string
	widths []int
	ref    func(tv.Channel) string
	set    func(*tv.Repository, context.Context, string, int64, string) (tv.Channel, error)
}

var (
	tvLogoImage = tvChannelImage{
		kind: tvChannelLogoKind, widths: tvChannelLogoWidths,
		ref: func(c tv.Channel) string { return c.ArtworkRef },
		set: (*tv.Repository).SetChannelArtwork,
	}
	// tvOnScreenImage shows over the picture in place of the logo. It is
	// drawn at up to a fifth of the screen's width, so its variant is wider.
	// That is a size internal/artworkkey generates, as a backup expects.
	tvOnScreenImage = tvChannelImage{
		kind: "on-screen", widths: []int{500},
		ref: func(c tv.Channel) string { return c.OnScreenLogoRef },
		set: (*tv.Repository).SetChannelOnScreenLogo,
	}
)

func (i tvChannelImage) dir(channelID string) string {
	return collectionImageDir(tvChannelImagePrefix, channelID, i.kind)
}

// servedKey is the key the channel's image is served from, or "" when it has
// none. Only a key in the image's own directory of the channel is served, so
// a row that names any other object cannot make the server sign it.
func (i tvChannelImage) servedKey(channel tv.Channel) string {
	if !isTVLogoKey(i.dir(channel.ID)+"/", i.ref(channel)) {
		return ""
	}
	return artworkkey.Variant(i.ref(channel), "w"+strconv.Itoa(i.widths[0]))
}

// tvChannelLogoURLs signs the logos of channels in one batch, keyed by
// channel id. A channel without a logo, and every channel when no resolver
// is configured, has no entry.
func tvChannelLogoURLs(ctx context.Context, resolver artworkurl.Resolver, channels []tv.Channel) map[string]string {
	return tvLogoImage.urls(ctx, resolver, channels)
}

func (i tvChannelImage) urls(ctx context.Context, resolver artworkurl.Resolver, channels []tv.Channel) map[string]string {
	urls := map[string]string{}
	if resolver == nil {
		return urls
	}
	keys := make(map[string]string, len(channels))
	var wanted []string
	for _, channel := range channels {
		if key := i.servedKey(channel); key != "" {
			keys[channel.ID] = key
			wanted = append(wanted, key)
		}
	}
	if len(wanted) == 0 {
		return urls
	}
	resolved := resolver.ResolveURLs(ctx, wanted)
	for id, key := range keys {
		if url := resolved[key].URL; url != "" {
			urls[id] = url
		}
	}
	return urls
}

// SetArtwork installs where the viewer reads sign channel logos.
func (h *TVViewerHandler) SetArtwork(resolver artworkurl.Resolver) { h.logoURLs = resolver }

// TVLiveLogos signs the URLs of the logos live sources name for their
// channels, which the server fetches and serves itself (channellogo), with
// the plate of each it has rendered.
type TVLiveLogos interface {
	Logos(ctx context.Context, channelIDs []string) (urls, tones map[string]string)
}

// TVAdminLiveLogos is a TVLiveLogos that also signs, for an administrator's
// read, the logo a live channel's source names whether or not a viewer may
// see the channel (channellogo.Service.AdminLogoURLs): beside an uploaded
// logo, for a channel off or not listed, or of a source that is off.
type TVAdminLiveLogos interface {
	AdminLogoURLs(ctx context.Context, channelIDs []string) map[string]string
}

// SetLiveLogos installs where live channels without an uploaded logo get
// their source's. live is asked on each read and may answer nil: the live
// core's logo part is then not in the build.
func (h *TVViewerHandler) SetLiveLogos(live func() TVLiveLogos) { h.liveLogos = live }

// signLogos fills LogoURL on each channel that has a logo: the one an
// administrator uploaded, else, on a live channel, the one its source names.
// OnScreenLogoURL is the image uploaded to show over the picture, else that.
func (h *TVViewerHandler) signLogos(ctx context.Context, channels ...*tv.VisibleChannel) {
	plain := make([]tv.Channel, len(channels))
	for i, channel := range channels {
		plain[i] = channel.Channel
	}
	urls, tones := channelLogoURLs(ctx, h.logoURLs, h.liveLogos, plain)
	onScreen := tvOnScreenImage.urls(ctx, h.logoURLs, plain)
	for _, channel := range channels {
		channel.LogoURL, channel.LogoTone = urls[channel.ID], tones[channel.ID]
		channel.OnScreenLogoURL = cmp.Or(onScreen[channel.ID], channel.LogoURL)
	}
}

// channelLogoURLs signs the logo of each of channels that has one, keyed by
// channel id: the one an administrator uploaded (resolver), else, on a live
// channel, the one its source names (live, asked once; nil, or answering
// nil, gives none). A channel without either has no entry. tones are the
// plates of the source logos the server judged; an uploaded logo has none.
func channelLogoURLs(ctx context.Context, resolver artworkurl.Resolver, live func() TVLiveLogos, channels []tv.Channel) (urls, tones map[string]string) {
	urls, tones = tvChannelLogoURLs(ctx, resolver, channels), map[string]string{}
	var sourced []string
	for _, channel := range channels {
		if urls[channel.ID] == "" && channel.ID != "" && channel.SourceID != tv.ScheduledSourceID {
			sourced = append(sourced, channel.ID)
		}
	}
	if len(sourced) == 0 || live == nil {
		return urls, tones
	}
	source := live()
	if source == nil {
		return urls, tones
	}
	liveURLs, liveTones := source.Logos(ctx, sourced)
	for id, url := range liveURLs {
		if urls[id] == "" && url != "" {
			urls[id] = url
			if tone := liveTones[id]; tone != "" {
				tones[id] = tone
			}
		}
	}
	return urls, tones
}

func pointersTo[T any](values []T) []*T {
	out := make([]*T, len(values))
	for i := range values {
		out[i] = &values[i]
	}
	return out
}

// SetArtwork installs where channel logos are stored and how their URLs are
// signed. Without a store a logo upload answers that storage is unavailable.
func (h *TVAdminHandler) SetArtwork(store blobstore.Store, resolver artworkurl.Resolver) {
	h.artwork, h.logoURLs = store, resolver
}

// SetLiveLogos installs where a live channel's source logo is signed, as
// TVViewerHandler.SetLiveLogos does: an administrator sees it beside an
// uploaded one, to go back to it.
func (h *TVAdminHandler) SetLiveLogos(live func() TVLiveLogos) { h.liveLogos = live }

// signAdminLogos fills each channel's LogoURL (the uploaded logo) and, on a
// live channel, SourceLogoURL (its source's).
func (h *TVAdminHandler) signAdminLogos(ctx context.Context, channels []tv.AdminChannel) {
	plain := make([]tv.Channel, len(channels))
	var live []string
	for i, channel := range channels {
		plain[i] = channel.Channel
		if channel.Live != nil {
			live = append(live, channel.ID)
		}
	}
	urls, onScreen := tvChannelLogoURLs(ctx, h.logoURLs, plain), tvOnScreenImage.urls(ctx, h.logoURLs, plain)
	var sourced map[string]string
	if len(live) > 0 && h.liveLogos != nil {
		if source := h.liveLogos(); source != nil {
			if admin, ok := source.(TVAdminLiveLogos); ok {
				sourced = admin.AdminLogoURLs(ctx, live)
			} else {
				sourced, _ = source.Logos(ctx, live)
			}
		}
	}
	for i := range channels {
		channels[i].LogoURL = urls[channels[i].ID]
		channels[i].OnScreenLogoURL = onScreen[channels[i].ID]
		channels[i].SourceLogoURL = sourced[channels[i].ID]
	}
}

// AdminChannelLogos signs the logo each of channels shows an administrator,
// keyed by channel id: the one uploaded, else its source's, whether or not a
// viewer may see the channel.
func (h *TVAdminHandler) AdminChannelLogos(ctx context.Context, channels []tv.Channel) map[string]string {
	rows := make([]tv.AdminChannel, len(channels))
	for i, channel := range channels {
		rows[i].Channel = channel
		if channel.SourceID != tv.ScheduledSourceID {
			rows[i].Live = &tv.LiveOrigin{}
		}
	}
	h.signAdminLogos(ctx, rows)
	urls := make(map[string]string, len(rows))
	for _, row := range rows {
		if url := cmp.Or(row.LogoURL, row.SourceLogoURL); url != "" {
			urls[row.ID] = url
		}
	}
	return urls
}

func (h *TVAdminHandler) withAdminLogo(ctx context.Context, channel tv.AdminChannel) tv.AdminChannel {
	one := []tv.AdminChannel{channel}
	h.signAdminLogos(ctx, one)
	return one[0]
}

// SetAdminTVChannelLogo makes the image in data the logo of the channel if
// the channel still has revision. The image is stored under a new key before
// the channel is changed, and the logo it replaces is removed only after, so
// a failure at any step leaves the channel with the logo it had.
func (h *TVAdminHandler) SetAdminTVChannelLogo(ctx context.Context, id string, revision int64, data []byte) (tv.AdminChannel, error) {
	return h.setChannelImage(ctx, tvLogoImage, id, revision, data)
}

// SetAdminTVChannelOnScreenLogo does as SetAdminTVChannelLogo for the image a
// scheduled channel shows over its picture in place of its logo.
func (h *TVAdminHandler) SetAdminTVChannelOnScreenLogo(ctx context.Context, id string, revision int64, data []byte) (tv.AdminChannel, error) {
	return h.setChannelImage(ctx, tvOnScreenImage, id, revision, data)
}

func (h *TVAdminHandler) setChannelImage(ctx context.Context, image tvChannelImage, id string, revision int64, data []byte) (tv.AdminChannel, error) {
	if h.artwork == nil {
		return tv.AdminChannel{}, &APIError{Status: http.StatusServiceUnavailable, Code: policyErrorUnavailable, Message: "Image storage is not configured."}
	}
	if len(data) == 0 || len(data) > TVChannelLogoMaxBytes {
		return tv.AdminChannel{}, invalidCollectionImage("The logo must be a non-empty image of at most 10 MiB.", nil)
	}
	// The image library reads more formats than a logo may be, and the
	// part's declared type is the sender's word. The bytes decide.
	if !slices.Contains(tvChannelLogoTypes, http.DetectContentType(data)) {
		return tv.AdminChannel{}, invalidCollectionImage("The logo must be a JPEG, PNG or WebP image.", nil)
	}
	// Judge the revision before the image is decoded and stored: a stale
	// write should cost nothing.
	current, err := h.repo.GetChannel(ctx, id)
	if err != nil {
		return tv.AdminChannel{}, err
	}
	if current.Revision != revision {
		return tv.AdminChannel{}, tv.ErrStaleRevision
	}
	if image.kind == tvOnScreenImage.kind && current.SourceID != tv.ScheduledSourceID {
		return tv.AdminChannel{}, &tv.FieldError{Field: "image", Detail: "an on-screen logo is only for a scheduled channel"}
	}
	dir := image.dir(id)
	variants, err := generateCollectionImageVariants(data, image.widths)
	if err != nil {
		return tv.AdminChannel{}, collectionArtworkError(err, "Could not process the logo.")
	}
	stored := variants.result.Revision()
	key, err := storeCollectionImageVariants(ctx, h.artwork, dir, stored, variants)
	if err != nil {
		// The objects are written one after the other, so a failure can
		// leave some of them. They are of this upload's content revision;
		// removing that revision leaves a logo the channel already has of
		// the same content alone (cleanUpImage checks the row).
		h.cleanUpImage(ctx, image, id, artworkkey.Original(dir, stored, ""))
		return tv.AdminChannel{}, collectionArtworkError(err, "Could not store the logo.")
	}
	if err := h.writeImage(ctx, image, id, revision, key); err != nil {
		// The channel moved on or went: the objects just written belong to
		// nothing, unless the row came to name the same content meanwhile.
		h.cleanUpImage(ctx, image, id, key)
		return tv.AdminChannel{}, err
	}
	h.cleanUpImage(ctx, image, id, image.ref(current))
	return h.logoWritten(ctx, id)
}

// DeleteAdminTVChannelLogo takes the channel's logo away if the channel still
// has revision. A channel without one is left as it is, at its revision.
func (h *TVAdminHandler) DeleteAdminTVChannelLogo(ctx context.Context, id string, revision int64) (tv.AdminChannel, error) {
	return h.deleteChannelImage(ctx, tvLogoImage, id, revision)
}

// DeleteAdminTVChannelOnScreenLogo takes away the image shown in place of the
// logo, as DeleteAdminTVChannelLogo does the logo.
func (h *TVAdminHandler) DeleteAdminTVChannelOnScreenLogo(ctx context.Context, id string, revision int64) (tv.AdminChannel, error) {
	return h.deleteChannelImage(ctx, tvOnScreenImage, id, revision)
}

func (h *TVAdminHandler) deleteChannelImage(ctx context.Context, image tvChannelImage, id string, revision int64) (tv.AdminChannel, error) {
	current, err := h.repo.GetChannel(ctx, id)
	if err != nil {
		return tv.AdminChannel{}, err
	}
	if current.Revision != revision {
		return tv.AdminChannel{}, tv.ErrStaleRevision
	}
	if image.ref(current) == "" {
		return h.GetAdminTVChannel(ctx, id)
	}
	if err := h.writeImage(ctx, image, id, revision, ""); err != nil {
		return tv.AdminChannel{}, err
	}
	h.cleanUpImage(ctx, image, id, image.ref(current))
	return h.logoWritten(ctx, id)
}

// writeImage stores ref as the channel's image and records the change.
func (h *TVAdminHandler) writeImage(ctx context.Context, image tvChannelImage, id string, revision int64, ref string) error {
	return h.write(ctx, func(repo *tv.Repository, tx pgx.Tx) ([]*auditmutation.Entry, error) {
		before, err := repo.GetChannel(ctx, id)
		if err != nil {
			return nil, err
		}
		after, err := image.set(repo, ctx, id, revision, ref)
		if err != nil {
			return nil, err
		}
		return recordTVChannel(ctx, tx, &before, &after)
	})
}

func isTVLogoKey(dir, key string) bool {
	name, ok := strings.CutPrefix(key, dir)
	return ok && name != "" && !strings.Contains(name, "/")
}

// Delete only the previous revision. The channel can be gone if the upload
// raced a deletion, or it can already point at the same bytes again.
func (h *TVAdminHandler) cleanUpImage(ctx context.Context, image tvChannelImage, id, oldRef string) {
	dir := image.dir(id) + "/"
	if h.artwork == nil || !isTVLogoKey(dir, oldRef) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), collectionImageCleanupTimeout)
	defer cancel()
	current, err := h.repo.GetChannel(ctx, id)
	if err != nil && !errors.Is(err, tv.ErrNotFound) {
		slog.WarnContext(ctx, "TV logo cleanup skipped", "component", "tv", "error", err)
		return
	}
	revision := artworkkey.Revision(oldRef)
	if isTVLogoKey(dir, image.ref(current)) && artworkkey.Revision(image.ref(current)) == revision {
		return
	}
	keys := []string{artworkkey.Original(dir, revision, ".webp")}
	for _, width := range image.widths {
		keys = append(keys, artworkkey.Build(dir, "w"+strconv.Itoa(width), revision, ".webp"))
	}
	if _, err := h.artwork.Delete(ctx, keys); err != nil {
		slog.WarnContext(ctx, "TV logo cleanup failed", "component", "tv", "error", err)
	}
}

func (h *TVAdminHandler) logoWritten(ctx context.Context, id string) (tv.AdminChannel, error) {
	slog.InfoContext(ctx, "TV channel logo changed", "component", "tv", "tv_channel_id", id)
	h.events.ChannelsChanged(ctx, id)
	return h.GetAdminTVChannel(ctx, id)
}
