package jellycompat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/subtitles"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// subtitleSelectionVersion is a fixture with one video, one audio, one embedded
// default text subtitle (stream index 2), one external text subtitle (stream
// index 3), and one bitmap subtitle that requires burn-in (not streamable).
func subtitleSelectionVersion() catalog.FileVersion {
	return catalog.FileVersion{
		FileID:    42,
		Duration:  3600,
		Container: "mkv",
		Bitrate:   8000,
		VideoTracks: []models.VideoTrack{
			{Codec: "h264", Width: 1920, Height: 1080},
		},
		AudioTracks: []models.AudioTrack{
			{Codec: "aac", Default: true, Title: "Main"},
		},
		SubtitleTracks: []catalog.VersionSubtitleTrack{
			{Index: 2, Codec: "subrip", Language: "eng", Title: "English", Default: true},
			{Codec: "srt", Language: "spa", Title: "Spanish", External: true},
			{Codec: "dvd_subtitle", Language: "fre", Title: "French (bitmap)"},
		},
	}
}

func newSubtitleSelectionHandler(t *testing.T) (*PlaybackHandler, string) {
	t.Helper()
	codec := NewResourceIDCodec()
	contentID := "movie-1"
	routeID := codec.EncodeStringID(EncodedIDItem, contentID)
	version := subtitleSelectionVersion()

	handler := &PlaybackHandler{
		content: &stubContentService{detail: &upstreamItemDetail{
			ContentID: contentID,
			Versions:  []catalog.FileVersion{version},
		}},
		codec:          codec,
		deviceProfiles: NewDeviceProfileStore(time.Hour, nil),
		playbackStore:  NewPlaybackSessionStore(time.Hour, nil),
		SubtitleRepo: fakeSubtitleRepository{downloaded: map[int][]subtitles.DownloadedSubtitle{
			42: {
				{MediaFileID: 42, Language: "deu", Format: subtitles.FormatSRT, Provider: "opensubtitles"},
			},
		}},
	}
	return handler, routeID
}

// servePlaybackInfo posts body to /Items/{routeID}/PlaybackInfo as the
// token-1 session and returns the recorded response.
func servePlaybackInfo(handler *PlaybackHandler, routeID, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/Items/"+routeID+"/PlaybackInfo", strings.NewReader(body))
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("id", routeID)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx))
	req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, &Session{Token: "token-1"}))

	rr := httptest.NewRecorder()
	handler.HandlePlaybackInfo(rr, req)
	return rr
}

func postPlaybackInfo(t *testing.T, handler *PlaybackHandler, routeID, body string) playbackInfoResponseDTO {
	t.Helper()
	rr := servePlaybackInfo(handler, routeID, body)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var resp playbackInfoResponseDTO
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if len(resp.MediaSources) != 1 {
		t.Fatalf("media sources = %d, want 1", len(resp.MediaSources))
	}
	return resp
}

// A source that direct plays with an embedded image subtitle selected also
// direct streams, as in Jellyfin 10.11: the original file carries the track.
// Clients such as Jellyfin MPV Shim open only a DirectStream or TranscodingUrl
// route and found neither (#5871). A request that refuses direct stream keeps
// that refusal.
func TestPlaybackInfoImageSubtitleKeepsDirectStreamWithDirectPlay(t *testing.T) {
	const embedImage = `"SubtitleProfiles":[{"Format":"dvdsub","Method":"Embed"},{"Format":"pgssub","Method":"Embed"}]`
	for _, tc := range []struct {
		name                     string
		body                     string
		directPlay, directStream bool
	}{
		{"embedded image subtitle", `{"SubtitleStreamIndex":4,"DeviceProfile":{` + embedImage + `}}`, true, true},
		{"direct stream refused", `{"SubtitleStreamIndex":4,"EnableDirectStream":false,"DeviceProfile":{` + embedImage + `}}`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, item := newSubtitleSelectionHandler(t)
			source := postPlaybackInfo(t, h, item, tc.body).MediaSources[0]
			if source.SupportsDirectPlay != tc.directPlay || source.SupportsDirectStream != tc.directStream {
				t.Fatalf("DirectPlay=%v DirectStream=%v, want %v %v", source.SupportsDirectPlay, source.SupportsDirectStream, tc.directPlay, tc.directStream)
			}
			if tc.directPlay && (!strings.Contains(source.DirectStreamURL, "static=true") || source.TranscodingURL != "") {
				t.Fatalf("DirectStreamUrl=%q TranscodingUrl=%q", source.DirectStreamURL, source.TranscodingURL)
			}
		})
	}
}

// Jellyfin has one subtitle language, so the fallback must rank after the
// preferred language instead of joining it in one list of equals.
func TestDefaultSubtitleStreamUsesFallbackLanguageInOrder(t *testing.T) {
	track := func(index int, language string, forced bool) catalog.VersionSubtitleTrack {
		return catalog.VersionSubtitleTrack{Index: index, Codec: "subrip", Language: language, Forced: forced}
	}
	english, dutch := track(2, "eng", false), track(3, "dut", false)
	defaultForcedEnglish := track(5, "eng", true)
	defaultForcedEnglish.Default = true
	defaultFrench, externalEnglish := track(6, "fre", false), track(7, "eng", false)
	defaultFrench.Default, externalEnglish.External = true, true
	for name, tc := range map[string]struct {
		mode, preferred, fallback, audio string
		tracks                           []catalog.VersionSubtitleTrack
		hideForced                       bool
		want                             int // 0 for none
	}{
		"preferred wins over an earlier fallback track":   {"auto", "nl", "en", "kor", []catalog.VersionSubtitleTrack{english, dutch}, false, 3},
		"fallback when preferred is missing":              {"auto", "nl", "en", "kor", []catalog.VersionSubtitleTrack{english}, false, 2},
		"no fallback set":                                 {"auto", "nl", "", "kor", []catalog.VersionSubtitleTrack{english}, false, 0},
		"auto with fallback audio":                        {"auto", "nl", "en", "eng", []catalog.VersionSubtitleTrack{english}, false, 0},
		"auto with fallback audio keeps forced":           {"auto", "nl", "en", "eng", []catalog.VersionSubtitleTrack{english, track(4, "eng", true)}, false, 4},
		"auto with preferred audio":                       {"auto", "nl", "en", "dut", []catalog.VersionSubtitleTrack{english}, false, 0},
		"always with fallback audio":                      {"always", "nl", "en", "eng", []catalog.VersionSubtitleTrack{english}, false, 2},
		"off":                                             {"off", "nl", "en", "kor", []catalog.VersionSubtitleTrack{english}, false, 0},
		"no preferred language":                           {"always", "", "nl", "kor", []catalog.VersionSubtitleTrack{english, dutch}, false, 2},
		"preferred variant before fallback":               {"auto", "pt-BR", "en", "kor", []catalog.VersionSubtitleTrack{english, track(4, "pt-PT", false)}, false, 4},
		"fallback variant":                                {"auto", "nl", "en-GB", "kor", []catalog.VersionSubtitleTrack{track(4, "en-US", false)}, false, 4},
		"full fallback replaces forced preferred":         {"auto", "nl", "en", "kor", []catalog.VersionSubtitleTrack{defaultForcedEnglish, english, track(4, "dut", true)}, false, 2},
		"always: full fallback replaces forced preferred": {"always", "nl", "en", "eng", []catalog.VersionSubtitleTrack{defaultForcedEnglish, english, track(4, "dut", true)}, false, 2},
		"forced preferred without a full fallback":        {"auto", "nl", "en", "kor", []catalog.VersionSubtitleTrack{track(5, "eng", true), track(4, "dut", true)}, false, 4},
		"forced preferred with fallback audio":            {"auto", "nl", "en", "eng", []catalog.VersionSubtitleTrack{english, track(4, "dut", true)}, false, 4},
		"forced preferred with no fallback set":           {"auto", "nl", "", "kor", []catalog.VersionSubtitleTrack{english, track(4, "dut", true)}, false, 4},
		"default mode can't start the full fallback":      {"", "nl", "en", "kor", []catalog.VersionSubtitleTrack{english, track(4, "dut", true)}, false, 4},
		"default mode starts an external full fallback":   {"", "nl", "en", "kor", []catalog.VersionSubtitleTrack{defaultFrench, track(4, "dut", true), externalEnglish}, false, 7},
		"undeliverable preferred track":                   {"auto", "nl", "en", "kor", []catalog.VersionSubtitleTrack{{Index: 3, Codec: "arib_caption", Language: "dut"}, english}, false, 2},
		"hidden forced preferred track":                   {"always", "nl", "en", "kor", []catalog.VersionSubtitleTrack{english, track(4, "dut", true)}, true, 2},
	} {
		t.Run(name, func(t *testing.T) {
			got := compatDetailSubtitleStreamIndex(&upstreamItemDetail{
				SubtitleLanguage: tc.preferred, SubtitleFallbackLanguage: tc.fallback,
				SubtitleMode: tc.mode, SubtitleModeSet: tc.mode != "", ShowForcedSubtitles: !tc.hideForced,
			}, catalog.FileVersion{
				VideoTracks:    []models.VideoTrack{{Codec: "h264"}},
				AudioTracks:    []models.AudioTrack{{Language: tc.audio, Codec: "aac", Default: true}},
				SubtitleTracks: tc.tracks,
			}, nil, "", nil)
			index := 0
			if got != nil {
				index = *got
			}
			if index != tc.want {
				t.Fatalf("stream = %d, want %d", index, tc.want)
			}
		})
	}
}

// With a fallback set, an exact remembered pick wins in Smart mode too, but not
// a forced track the viewer has since hidden. A pick the file only resembles
// gives way to the fallback. Default mode ignores picks.
func TestFallbackSubtitleHonorsRememberedTrack(t *testing.T) {
	track := func(index int, language string, forced bool) catalog.VersionSubtitleTrack {
		return catalog.VersionSubtitleTrack{Index: index, Codec: "subrip", Language: language, Forced: forced}
	}
	english, forcedEnglish, forcedDutch := track(2, "eng", false), track(5, "eng", true), track(4, "dut", true)
	fullDutch := track(0, "dut", false)
	reencoded := forcedDutch
	reencoded.Codec = "ass"
	for name, tc := range map[string]struct {
		mode, fallback string
		showForced     bool
		pick           catalog.VersionSubtitleTrack
		tracks         []catalog.VersionSubtitleTrack
		want           int // 0 for none
	}{
		"smart":                        {"auto", "en", true, forcedEnglish, []catalog.VersionSubtitleTrack{english, forcedEnglish}, 5},
		"smart with forced hidden":     {"auto", "en", false, forcedEnglish, []catalog.VersionSubtitleTrack{english, forcedEnglish}, 2},
		"default":                      {"", "en", true, english, []catalog.VersionSubtitleTrack{english}, 0},
		"smart: only a forced sibling": {"auto", "en", true, fullDutch, []catalog.VersionSubtitleTrack{forcedDutch, english}, 2},
		"always: a forced sibling":     {"always", "en", true, fullDutch, []catalog.VersionSubtitleTrack{forcedDutch, english}, 2},
		"always: forced, other codec":  {"always", "en", true, reencoded, []catalog.VersionSubtitleTrack{forcedDutch, english}, 2},
		"smart: forced, other codec":   {"auto", "en", true, reencoded, []catalog.VersionSubtitleTrack{forcedDutch, english}, 2},
		"no fallback set":              {"always", "", true, fullDutch, []catalog.VersionSubtitleTrack{forcedDutch, english}, 4},
	} {
		t.Run(name, func(t *testing.T) {
			got := compatDetailSubtitleStreamIndex(&upstreamItemDetail{
				SubtitleLanguage: "nl", SubtitleFallbackLanguage: tc.fallback,
				SubtitleMode: tc.mode, SubtitleModeSet: tc.mode != "", ShowForcedSubtitles: tc.showForced,
				SubtitleTrackSignature: &userstore.SubtitleTrackSignature{
					Source: "embedded", Language: tc.pick.Language, Codec: tc.pick.Codec, Forced: tc.pick.Forced,
				},
			}, catalog.FileVersion{
				VideoTracks:    []models.VideoTrack{{Codec: "h264"}},
				AudioTracks:    []models.AudioTrack{{Language: "kor", Codec: "aac", Default: true}},
				SubtitleTracks: tc.tracks,
			}, nil, "", nil)
			index := 0
			if got != nil {
				index = *got
			}
			if index != tc.want {
				t.Fatalf("stream = %d, want %d", index, tc.want)
			}
		})
	}
}
