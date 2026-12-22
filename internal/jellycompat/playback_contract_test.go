package jellycompat

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/playback"

	"context"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
	"github.com/go-chi/chi/v5"
)

func TestBitrateProbeHonorsSize(t *testing.T) {
	for _, tc := range []struct {
		query        string
		status, size int
	}{{"", 200, 102400}, {"?size=1", 200, 1}, {"?SIZE=32769", 200, 32769}, {"?size=0", 400, 0}, {"?size=100000001", 400, 0}} {
		t.Run(tc.query, func(t *testing.T) {
			rr := httptest.NewRecorder()
			(&PlaybackHandler{}).HandleBitrateTest(rr, httptest.NewRequest("GET", "/Playback/BitrateTest"+tc.query, nil))
			if rr.Code != tc.status || (tc.status == 200 && rr.Body.Len() != tc.size) {
				t.Fatalf("status=%d bytes=%d", rr.Code, rr.Body.Len())
			}
		})
	}
}

// A compressing proxy must not be able to shrink the probe, or clients measure
// an inflated bandwidth.
func TestBitrateProbeIsIncompressible(t *testing.T) {
	probe := func() []byte {
		rr := httptest.NewRecorder()
		(&PlaybackHandler{}).HandleBitrateTest(rr, httptest.NewRequest("GET", "/Playback/BitrateTest?size=200000", nil))
		if rr.Code != 200 || rr.Body.Len() != 200000 {
			t.Fatalf("status=%d bytes=%d", rr.Code, rr.Body.Len())
		}
		return rr.Body.Bytes()
	}
	first := probe()
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	_, _ = zw.Write(first)
	_ = zw.Close()
	if compressed.Len() < len(first) {
		t.Fatalf("payload compressed from %d to %d bytes", len(first), compressed.Len())
	}
	if bytes.Equal(first, probe()) {
		t.Fatal("two probes returned identical payloads")
	}
}

func TestPlaybackConstraintsFreezeTransportAndRecipe(t *testing.T) {
	version := catalog.FileVersion{FileID: 42, Container: "mkv", CodecVideo: "h264", CodecAudio: "aac", Bitrate: 60000, VideoTracks: []models.VideoTrack{{Codec: "h264", Width: 1920, Height: 1080}}, AudioTracks: []models.AudioTrack{{Codec: "aac", Channels: 6}}}
	h := &PlaybackHandler{codec: NewResourceIDCodec()}
	profile := DeviceProfile{DirectPlayProfiles: []DirectPlayProfile{{Type: "Video", Container: "mkv", VideoCodec: "h264", AudioCodec: "aac"}}, TranscodingProfiles: []TranscodingProfile{{Type: "Video", Container: "ts", Protocol: "hls", VideoCodec: "h264", AudioCodec: "aac"}, {Type: "Video", Container: "mp4", Protocol: "hls", VideoCodec: "h264", AudioCodec: "aac"}}}
	for _, tc := range []struct {
		name       string
		req        playbackInfoRequest
		profileCap int64
	}{{"body", playbackInfoRequest{MaxStreamingBitrate: 4000000}, 0}, {"profile", playbackInfoRequest{}, 4000000}, {"tighter profile", playbackInfoRequest{MaxStreamingBitrate: 8000000}, 4000000}} {
		t.Run(tc.name, func(t *testing.T) {
			p := profile
			p.MaxStreamingBitrate = tc.profileCap
			s := h.buildPlaybackSource("item", "play", version, p, tc.req, true)
			if s.SupportsDirectPlay || s.SupportsDirectStream || s.HLSRemux || !s.SupportsTranscoding || s.TargetBitrateKbps != 3608 {
				t.Fatalf("source=%+v", s)
			}
			data, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			var persisted PlaybackMediaSource
			if err = json.Unmarshal(data, &persisted); err != nil || persisted.TargetBitrateKbps != 3608 {
				t.Fatalf("persisted=%+v err=%v", persisted, err)
			}
		})
	}
	s := h.buildPlaybackSource("item", "play", version, profile, playbackInfoRequest{MaxAudioChannels: 1}, true)
	if s.SupportsDirectPlay || s.SupportsDirectStream || s.TargetAudioChannels != 1 {
		t.Fatalf("mono source=%+v", s)
	}
	version.Bitrate = 2000
	s = h.buildPlaybackSource("item", "play", version, profile, playbackInfoRequest{MaxStreamingBitrate: 4000000}, true)
	if !s.SupportsDirectPlay {
		t.Fatal("below ceiling original lost")
	}
	q := playbackInfoRequest{MaxStreamingBitrate: 9000000, MaxAudioChannels: 6, StartTimeTicks: 1}
	applyPlaybackQueryOverrides(&q, url.Values{"maxstreamingbitrate": {"4000000"}, "maxaudiochannels": {"1"}, "starttimeticks": {"50000000"}})
	if q.MaxStreamingBitrate != 4000000 || q.MaxAudioChannels != 1 || q.StartTimeTicks != 50000000 {
		t.Fatalf("query=%+v", q)
	}
}

func TestServerBitrateCapNegotiatesAndFreezesCompliantSource(t *testing.T) {
	version := catalog.FileVersion{FileID: 42, Container: "mkv", CodecVideo: "h264", CodecAudio: "aac", Bitrate: 8_000, VideoTracks: []models.VideoTrack{{Codec: "h264", Width: 1920, Height: 1080}}, AudioTracks: []models.AudioTrack{{Codec: "aac", Channels: 2}}}
	h := &PlaybackHandler{codec: NewResourceIDCodec()}
	profile := DeviceProfile{DirectPlayProfiles: []DirectPlayProfile{{Type: "Video", Container: "mkv", VideoCodec: "h264", AudioCodec: "aac"}}, TranscodingProfiles: []TranscodingProfile{{Type: "Video", Container: "ts", Protocol: "hls", VideoCodec: "h264", AudioCodec: "aac"}}}
	request := playbackInfoRequest{serverBitrateCapKbps: 4_000, streamLocation: "remote"}
	source := h.buildPlaybackSource("item", "play", version, profile, request, true)
	if source.SupportsDirectPlay || source.SupportsDirectStream || !source.SupportsTranscoding || source.ServerBitrateCapKbps != 4_000 {
		t.Fatalf("over-limit source = %+v", source)
	}
	if source.TargetBitrateKbps+192 > 3_800 {
		t.Fatalf("transcode target exceeds reserved cap: %d + 192", source.TargetBitrateKbps)
	}
	data, err := json.Marshal(source)
	if err != nil {
		t.Fatal(err)
	}
	var persisted PlaybackMediaSource
	if err := json.Unmarshal(data, &persisted); err != nil || persisted.ServerBitrateCapKbps != 4_000 || persisted.TargetBitrateKbps != source.TargetBitrateKbps || persisted.StreamLocation != "remote" {
		t.Fatalf("frozen source = %+v, err = %v", persisted, err)
	}

	version.Bitrate = 3_000
	source = h.buildPlaybackSource("item", "play", version, profile, request, true)
	if !source.SupportsDirectPlay {
		t.Fatalf("source within limit should direct play: %+v", source)
	}
	request.MaxStreamingBitrate = 2_000_000
	source = h.buildPlaybackSource("item", "play", version, profile, request, true)
	if source.SupportsDirectPlay || source.TargetBitrateKbps+192 > 1_900 {
		t.Fatalf("lower client preference was not honored: %+v", source)
	}
}

func TestPlaybackInfoMonoOnlyTranscodingProfile(t *testing.T) {
	h, item := newSubtitleSelectionHandler(t)
	response := postPlaybackInfo(t, h, item, `{"MaxAudioChannels":1,"EnableDirectPlay":false,"EnableDirectStream":false,"DeviceProfile":{"TranscodingProfiles":[{"Type":"Video","Protocol":"hls","Container":"ts","VideoCodec":"h264","AudioCodec":"aac","MaxAudioChannels":"1"}]}}`)
	if len(response.MediaSources) != 1 || !response.MediaSources[0].SupportsTranscoding || response.MediaSources[0].TranscodingURL == "" {
		t.Fatalf("mono output unavailable: %+v", response)
	}
	_, source, ok := h.playbackStore.FindByRoute("token-1", response.MediaSources[0].ID)
	if !ok || source == nil || source.TargetAudioChannels != 1 || source.HLSRemux {
		t.Fatalf("mono recipe: %+v", source)
	}
}

func TestMonoOutputProfilePreservesTranscodeRestrictions(t *testing.T) {
	version := subtitleSelectionVersion()
	profile := DeviceProfile{TranscodingProfiles: []TranscodingProfile{{Type: "Video", Protocol: "hls", Container: "ts", VideoCodec: "h264", AudioCodec: "aac", MaxAudioChannels: "1"}}}
	h := &PlaybackHandler{codec: NewResourceIDCodec()}
	for _, tc := range []struct {
		name       string
		req        playbackInfoRequest
		resolution string
		allow4K    bool
		want       bool
	}{
		{"mono matches", playbackInfoRequest{MaxAudioChannels: 1}, "1080p", true, true},
		{"encoding disabled", playbackInfoRequest{MaxAudioChannels: 1, EnableTranscoding: new(false)}, "1080p", true, false},
		{"4K policy disabled", playbackInfoRequest{MaxAudioChannels: 1}, "2160p", false, false},
		{"bitrate too low", playbackInfoRequest{MaxAudioChannels: 1, MaxStreamingBitrate: 100000}, "1080p", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.req.EnableDirectPlay = new(false)
			tc.req.EnableDirectStream = new(false)
			version.Resolution = tc.resolution
			source := h.buildPlaybackSource("item", "play", version, profile, tc.req, tc.allow4K)
			if source.SupportsTranscoding != tc.want || source.CanBurnSubtitle != tc.want {
				t.Fatalf("transcoding=%v burn=%v want %v", source.SupportsTranscoding, source.CanBurnSubtitle, tc.want)
			}
		})
	}
}

func TestMonoTranscodingProfileMatchesActualContainer(t *testing.T) {
	version := subtitleSelectionVersion()
	version.CodecVideo = "h264"
	version.AudioTracks[0].Codec = "eac3"
	version.AudioTracks[0].Channels = 6
	h := &PlaybackHandler{codec: NewResourceIDCodec()}
	for _, container := range []string{"ts", "mp4"} {
		t.Run(container, func(t *testing.T) {
			profile := DeviceProfile{
				DirectPlayProfiles:  []DirectPlayProfile{{Type: "Video", Container: "mkv", VideoCodec: "h264", AudioCodec: "aac"}},
				TranscodingProfiles: []TranscodingProfile{{Type: "Video", Protocol: "hls", Container: container, VideoCodec: "h264", AudioCodec: "aac", MaxAudioChannels: "1"}},
			}
			source := h.buildPlaybackSource("item", "play", version, profile, playbackInfoRequest{MaxAudioChannels: 1}, true)
			source.HLSRemuxMPEGTS = source.hlsRemuxInTS
			dto := h.mediaSourceDTO("item", "play", source)
			if source.SupportsDirectPlay || !source.SupportsTranscoding || source.TargetAudioChannels != 1 || !source.HLSRemux || dto.TranscodingContainer != container || dto.TranscodingURL == "" {
				t.Fatalf("wrong negotiated container: source=%+v dto=%+v", source, dto)
			}
			stereo := h.buildPlaybackSource("item", "play", version, profile, playbackInfoRequest{MaxAudioChannels: 2}, true)
			if stereo.SupportsTranscoding || stereo.HLSRemux {
				t.Fatalf("mono-only profile accepted stereo output: %+v", stereo)
			}
		})
	}
}

func TestRemuxOnlyPublishedURLIsNotStatic(t *testing.T) {
	h := &PlaybackHandler{codec: NewResourceIDCodec()}
	dto := h.mediaSourceDTO("item", "play", PlaybackMediaSource{ID: "source", SupportsDirectStream: true})
	u, err := url.Parse(dto.DirectStreamURL)
	if err != nil {
		t.Fatal(err)
	}
	if u.Query().Get("static") != "false" {
		t.Fatalf("URL=%s", dto.DirectStreamURL)
	}
	dto = h.mediaSourceDTO("item", "play", PlaybackMediaSource{ID: "source", SupportsDirectPlay: true})
	u, _ = url.Parse(dto.DirectStreamURL)
	if u.Query().Get("static") != "true" {
		t.Fatalf("URL=%s", dto.DirectStreamURL)
	}
}

// Jellyfin Android TV retries a failed play with direct play off, then with
// direct stream off too. It plays the TranscodingUrl whenever DirectStream is
// set, and in that mode restarts playback forever trying to select the HLS
// audio track (#2645). As in Jellyfin 10.11, DirectStream comes with
// DirectPlay, and a retry keeps the video a copy when that can help.
func TestJellyfinAndroidTVRetriesCopyVideo(t *testing.T) {
	version := catalog.FileVersion{FileID: 7, Container: "mkv", CodecVideo: "h264", CodecAudio: "eac3", Resolution: "1080p", Bitrate: 10000,
		VideoTracks: []models.VideoTrack{{Codec: "h264", Profile: "High", Level: 41, Width: 1920, Height: 1080}},
		AudioTracks: []models.AudioTrack{{Codec: "eac3", Channels: 6, Default: true}}}
	// The relevant parts of the Jellyfin Android TV 0.19 default profile.
	profile := DeviceProfile{
		DirectPlayProfiles:  []DirectPlayProfile{{Type: "Video", Container: "mkv,mp4,ts", VideoCodec: "h264,hevc", AudioCodec: "aac,ac3,eac3,flac"}},
		TranscodingProfiles: []TranscodingProfile{{Type: "Video", Protocol: "hls", Container: "ts", VideoCodec: "hevc,h264", AudioCodec: "aac,ac3,eac3"}},
	}
	h := &PlaybackHandler{codec: NewResourceIDCodec(), JWTSecret: "secret", NodeKeys: nodeauthtest.SameKey("secret")}
	stereoAAC := version
	stereoAAC.CodecAudio = "aac"
	stereoAAC.AudioTracks = []models.AudioTrack{{Codec: "aac", Channels: 2, Default: true}}
	flac := version
	flac.CodecAudio = "flac"
	flac.AudioTracks = []models.AudioTrack{{Codec: "flac", Channels: 2, Default: true}}
	videoOnly := version
	videoOnly.CodecAudio = ""
	videoOnly.AudioTracks = nil
	for _, tc := range []struct {
		name                     string
		version                  catalog.FileVersion
		directPlay, directStream bool
		noDirectPlayProfiles     bool
		wantVideoCopy            bool
		wantAudioEncode          bool
	}{
		{name: "direct play also reports direct stream", version: version, directPlay: true, directStream: true},
		{name: "first retry copies video and audio", version: version, directStream: true, wantVideoCopy: true},
		{name: "second retry copies video and encodes audio", version: version, wantVideoCopy: true, wantAudioEncode: true},
		// Direct play accepts FLAC but HLS cannot carry it, so the audio is
		// encoded rather than the video.
		{name: "first retry encodes audio HLS cannot carry", version: flac, directStream: true, wantVideoCopy: true, wantAudioEncode: true},
		// Encoding AAC stereo to AAC stereo would repeat the stream that failed.
		{name: "second retry encodes video when the audio would not change", version: stereoAAC},
		// Without direct play profiles no audio counts as supported, which
		// must not turn an unchanged AAC track into a reason to copy.
		{name: "profile without direct play still encodes video for unchanged audio", version: stereoAAC, noDirectPlayProfiles: true},
		// A video-only source has no audio to change, so the copy would repeat
		// the stream that failed.
		{name: "second retry encodes video for a video-only source", version: videoOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := playbackInfoRequest{MaxStreamingBitrate: 100_000_000, EnableDirectPlay: new(tc.directPlay), EnableDirectStream: new(tc.directStream)}
			profile := profile
			if tc.noDirectPlayProfiles {
				profile.DirectPlayProfiles = nil
			}
			source := h.buildPlaybackSource("item", "play", tc.version, profile, req, true)
			if source.SupportsDirectPlay != tc.directPlay || source.SupportsDirectStream != tc.directPlay {
				t.Fatalf("direct play=%v direct stream=%v, want both %v", source.SupportsDirectPlay, source.SupportsDirectStream, tc.directPlay)
			}
			if tc.directPlay {
				return
			}
			if !source.SupportsTranscoding || compatHLSCopiesVideo(source) != tc.wantVideoCopy || source.TranscodeAudio != tc.wantAudioEncode {
				t.Fatalf("transcoding=%v copies video=%v audio encode=%v, want copies video=%v audio encode=%v",
					source.SupportsTranscoding, compatHLSCopiesVideo(source), source.TranscodeAudio, tc.wantVideoCopy, tc.wantAudioEncode)
			}
			dto := h.mediaSourceDTO("item", "play", source)
			if dto.DirectStreamURL != "" || dto.TranscodingURL == "" || len(tc.version.AudioTracks) > 0 && dto.DefaultAudioStreamIndex == nil {
				t.Fatalf("DirectStreamUrl=%q TranscodingUrl=%q DefaultAudioStreamIndex=%v", dto.DirectStreamURL, dto.TranscodingURL, dto.DefaultAudioStreamIndex)
			}
		})
	}
}

// Jellyfin Web hands any source whose TranscodingSubProtocol is hls to
// hls.js, even when it plays the static direct URL, so only a source played
// through its TranscodingUrl may say hls (#2879).
func TestTranscodingSubProtocolFollowsPlayedURL(t *testing.T) {
	// The direct-play and transcode-only cases are in
	// TestMediaSourceDTOOmitsTranscodingURLOnDirectPlaySources.
	h := &PlaybackHandler{codec: NewResourceIDCodec()}
	dto := h.mediaSourceDTO("item", "play", PlaybackMediaSource{ID: "source"})
	if dto.TranscodingSubProtocol != "http" {
		t.Fatalf("nothing playable: TranscodingSubProtocol = %q, want http", dto.TranscodingSubProtocol)
	}
}

func TestSubtitleTimingRequestTransformsOutput(t *testing.T) {
	r := httptest.NewRequest("GET", "/subtitle?EndPositionTicks=40000000&AddVttTimeMap=true", nil)
	route := chi.NewRouteContext()
	route.URLParams.Add("routeFormat", "vtt")
	route.URLParams.Add("routeStartPositionTicks", "20000000")
	r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, route))
	rr := httptest.NewRecorder()
	(&PlaybackHandler{}).deliverSubtitle(rr, r, "vtt", []byte("WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nfirst\n\n00:00:03.500 --> 00:00:06.000\nsecond\n\n00:00:07.000 --> 00:00:08.000\nlast\n"), playback.HLSMPEGTSTimestampOffset90k)
	body := rr.Body.String()
	// 2 s start plus the MPEG-TS muxer's 10 s shift, in 90 kHz ticks.
	if rr.Code != 200 || !strings.Contains(body, "MPEGTS:1080000") || !strings.Contains(body, "00:00:00.000 --> 00:00:01.000") || !strings.Contains(body, "00:00:01.500 --> 00:00:02.000") || strings.Contains(body, "last") {
		t.Fatalf("status=%d body=%s", rr.Code, body)
	}
}

// Copied timestamps keep cues on the source clock, so the map only carries
// the 10 s the MPEG-TS muxer adds to every HLS segment PTS (2 x -max_delay
// 5000000). Jellyfin writes the same MPEGTS:900000.
func TestSubtitleTimeMapMatchesMPEGTSMuxerShiftWithCopiedTimestamps(t *testing.T) {
	r := httptest.NewRequest("GET", "/subtitle?EndPositionTicks=40000000&CopyTimestamps=true&AddVttTimeMap=true", nil)
	route := chi.NewRouteContext()
	route.URLParams.Add("routeFormat", "vtt")
	route.URLParams.Add("routeStartPositionTicks", "20000000")
	r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, route))
	rr := httptest.NewRecorder()
	(&PlaybackHandler{}).deliverSubtitle(rr, r, "vtt", []byte("WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nfirst\n\n00:00:03.500 --> 00:00:06.000\nsecond\n"), playback.HLSMPEGTSTimestampOffset90k)
	body := rr.Body.String()
	if rr.Code != 200 || !strings.Contains(body, "X-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:900000\n") || !strings.Contains(body, "00:00:02.000 --> 00:00:03.000") || !strings.Contains(body, "00:00:03.500 --> 00:00:04.000") {
		t.Fatalf("status=%d body=%s", rr.Code, body)
	}
}

// The subtitle route reads the segment container from the play session's
// source: MPEG-TS sessions get the muxer shift, fMP4 sessions do not. Direct
// play and progressive remux have no HLS segments, so they get no shift either.
func TestHandleSubtitleStreamTimeMapFollowsSegmentContainer(t *testing.T) {
	subtitlePath := filepath.Join(t.TempDir(), "movie.en.vtt")
	if err := os.WriteFile(subtitlePath, []byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nHello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		videoCodec string
		playMethod string
		source     PlaybackMediaSource
		notHLS     bool
		want       string
	}{
		{name: "h264 transcode", videoCodec: "h264", source: PlaybackMediaSource{}, want: "MPEGTS:900000"},
		{name: "remux-ts-v1", videoCodec: "hevc", source: PlaybackMediaSource{HLSRemux: true, HLSRemuxMPEGTS: true}, want: "MPEGTS:900000"},
		{name: "mpeg2 copy", videoCodec: "mpeg2video", source: PlaybackMediaSource{HLSRemux: true}, want: "MPEGTS:900000"},
		{name: "remux-v1", videoCodec: "h264", source: PlaybackMediaSource{HLSRemux: true}, want: "MPEGTS:0"},
		{name: "hevc-v1", videoCodec: "h264", source: PlaybackMediaSource{TargetVideoCodec: "hevc"}, want: "MPEGTS:0"},
		{name: "started h264 transcode", videoCodec: "h264", playMethod: "transcode", want: "MPEGTS:900000"},
		{name: "direct play", videoCodec: "h264", playMethod: "direct", want: "MPEGTS:0"},
		{name: "not started without transcoding", videoCodec: "h264", notHLS: true, want: "MPEGTS:0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := &models.MediaFile{
				ID: 42, FilePath: "/media/movie.mkv", CodecVideo: tc.videoCodec,
				ExternalSubtitles: []models.ExternalSubtitle{{Path: subtitlePath, Language: "eng", Format: "vtt"}},
			}
			source := tc.source
			source.ID, source.FileID, source.SupportsTranscoding = "source-42", file.ID, !tc.notHLS
			store := NewPlaybackSessionStore(time.Hour, nil)
			store.Put(PlaybackSession{ID: "play-1", CompatToken: "token-1", RouteItemID: "item-1", UpstreamPlayMethod: tc.playMethod, MediaSources: []PlaybackMediaSource{source}})
			handler := &PlaybackHandler{playbackStore: store, fileResolver: testCompatFileResolver{file: file}}

			request := httptest.NewRequest("GET", "/subtitle?PlaySessionId=play-1&CopyTimestamps=true&AddVttTimeMap=true", nil)
			routeCtx := chi.NewRouteContext()
			routeCtx.URLParams.Add("routeItemId", "item-1")
			routeCtx.URLParams.Add("routeMediaSourceId", source.ID)
			routeCtx.URLParams.Add("routeIndex", strconv.Itoa(externalSubtitleRouteIndex(file, 0)))
			routeCtx.URLParams.Add("routeFormat", "vtt")
			ctx := context.WithValue(t.Context(), chi.RouteCtxKey, routeCtx)
			ctx = context.WithValue(ctx, compatSessionKey, &Session{Token: "token-1", StreamAppUserID: 7})
			recorder := httptest.NewRecorder()

			handler.HandleSubtitleStream(recorder, request.WithContext(ctx))

			want := "X-TIMESTAMP-MAP=LOCAL:00:00:00.000," + tc.want + "\n"
			if body := recorder.Body.String(); recorder.Code != 200 || !strings.Contains(body, want) {
				t.Fatalf("status=%d body=%q, want %q", recorder.Code, body, want)
			}
		})
	}
}

func TestSubtitleDeliveryMarksLTRAuthoredText(t *testing.T) {
	const srt = "1\n00:00:01,000 --> 00:00:02,000\nماذا حدث للتو؟ -\n\n" +
		"2\n00:00:03,000 --> 00:00:04,000\n...لأنه بالنسبة إليهم\n\n" +
		"3\n00:00:05,000 --> 00:00:06,000\nلقد انفجر -\n"
	for _, format := range []string{"srt", "vtt"} {
		r := httptest.NewRequest("GET", "/subtitle", nil)
		route := chi.NewRouteContext()
		route.URLParams.Add("routeFormat", format)
		r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, route))
		rr := httptest.NewRecorder()
		(&PlaybackHandler{}).deliverSubtitle(rr, r, "srt", []byte(srt), 0)
		if body := rr.Body.String(); rr.Code != 200 || strings.Count(body, "\u200e") != 3 || !strings.Contains(body, "\u200eلقد انفجر -") {
			t.Fatalf("%s: status=%d body=%q", format, rr.Code, body)
		}
	}
}

// Infuse drops an external subtitle sent without Content-Length (#4486), and
// net/http sends any body over its 2 KiB buffer chunked unless the handler
// states the length. The server mounts the compat router's compressor, as
// production does, and asks for gzip, as clients do. The subtitle URL is
// stable across play sessions, so a client revalidates it with its ETag.
func TestSubtitleResponsesStateContentLength(t *testing.T) {
	var srt, vtt, ass strings.Builder
	vtt.WriteString("WEBVTT\n\n")
	ass.WriteString("[Script Info]\nScriptType: v4.00+\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n")
	for i := range 80 {
		m, s := i*2/60, i*2%60
		fmt.Fprintf(&srt, "%d\n00:%02d:%02d,000 --> 00:%02d:%02d,500\nLine %d of a subtitle long enough to outgrow the buffer\n\n", i+1, m, s, m, s, i)
		fmt.Fprintf(&vtt, "00:%02d:%02d.000 --> 00:%02d:%02d.500\nLine %d of a subtitle long enough to outgrow the buffer\n\n", m, s, m, s, i)
		fmt.Fprintf(&ass, "Dialogue: 0,0:%02d:%02d.00,0:%02d:%02d.50,Default,,0,0,0,,Line %d of a subtitle long enough to outgrow the buffer\n", m, s, m, s, i) //nolint:misspell // ASS event keyword
	}
	// Past the 8 MiB the compressor holds to state an encoded length.
	longVTT := "WEBVTT\n\n" + strings.Repeat("00:00:01.000 --> 00:00:02.000\nA line of a long subtitle track\n\n", 160_000)
	r := chi.NewRouter()
	r.Use(compatCompressor())
	r.Get("/Videos/{routeItemId}/{routeMediaSourceId}/Subtitles/{routeIndex}/{routeStartPositionTicks}/stream.{routeFormat}", func(w http.ResponseWriter, r *http.Request) {
		source := r.URL.Query().Get("source")
		data := map[string]string{"srt": srt.String(), "vtt": vtt.String(), "ass": ass.String(), "longvtt": longVTT}[source]
		(&PlaybackHandler{}).deliverSubtitle(w, r, strings.TrimPrefix(source, "long"), []byte(data), 0)
	})
	srv := httptest.NewServer(r)
	defer srv.Close()
	for _, tc := range []struct{ name, route, query string }{
		{"srt as stored", "stream.srt", "source=srt"},
		{"vtt as stored", "stream.vtt", "source=vtt"},
		{"ass as stored", "stream.ass", "source=ass"},
		{"vtt windowed", "stream.vtt", "source=vtt&EndPositionTicks=6000000000"},
		{"vtt over 8 MiB", "stream.vtt", "source=longvtt"},
		{"json events", "stream.js", "source=vtt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, srv.URL+"/Videos/item/source/Subtitles/5/0/"+tc.route+"?"+tc.query, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Accept-Encoding", "gzip")
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusOK || len(resp.TransferEncoding) != 0 || resp.ContentLength != int64(len(body)) {
				t.Fatalf("status=%d Transfer-Encoding=%v Content-Length=%d, read %d bytes", resp.StatusCode, resp.TransferEncoding, resp.ContentLength, len(body))
			}
			req.Header.Set("If-None-Match", resp.Header.Get("ETag"))
			reval, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = reval.Body.Close()
			if vary := reval.Header.Values("Vary"); reval.StatusCode != http.StatusNotModified || len(vary) != 1 || vary[0] != "Accept-Encoding" {
				t.Fatalf("revalidation status=%d Vary=%q, want 304 with one Vary: Accept-Encoding", reval.StatusCode, vary)
			}
		})
	}
}

func TestBitmapSubtitleInventoryAndUnsupportedBurnIn(t *testing.T) {
	version := catalog.FileVersion{VideoTracks: []models.VideoTrack{{Codec: "h264"}}, SubtitleTracks: []catalog.VersionSubtitleTrack{{Index: 1, Codec: "hdmv_pgs_subtitle"}}}
	streams := buildMediaStreams("item", "source", version)
	if len(streams) != 2 || streams[1].IsTextSubtitleStream || streams[1].DeliveryURL != "" {
		t.Fatalf("streams=%+v", streams)
	}
	source := PlaybackMediaSource{Version: version, SupportsDirectPlay: true, SupportsTranscoding: true, SelectedSubtitleStreamIndex: new(1)}
	applyCompatSubtitleDelivery(&source, DeviceProfile{SubtitleProfiles: []SubtitleProfile{{Format: "hdmv_pgs_subtitle", Method: "Embed"}}}, false)
	if !source.SupportsDirectPlay || source.SupportsTranscoding {
		t.Fatalf("source=%+v", source)
	}
	source.SupportsTranscoding = true
	applyCompatSubtitleDelivery(&source, DeviceProfile{SubtitleProfiles: []SubtitleProfile{{Format: "hdmv_pgs_subtitle", Method: "Encode"}}}, false)
	if source.SupportsDirectPlay || source.SupportsTranscoding {
		t.Fatalf("unsupported burn-in=%+v", source)
	}
}

func TestEmbeddedSubtitleBurnInLocalAndRemoteRecipe(t *testing.T) {
	version := testCompatVersion()
	version.SubtitleTracks = []catalog.VersionSubtitleTrack{{Index: 3, Codec: "hdmv_pgs_subtitle"}}
	source := testCompatSource(NewResourceIDCodec(), version)
	source.CanBurnSubtitle = true
	source.SelectedSubtitleStreamIndex = new(3)
	applyCompatSubtitleDelivery(&source, DeviceProfile{SubtitleProfiles: []SubtitleProfile{{Format: "hdmv_pgs_subtitle", Method: "Encode"}}}, false)
	if !source.SubtitleBurnIn || !source.SupportsTranscoding || source.SupportsDirectPlay || source.HLSRemux {
		t.Fatalf("source=%+v", source)
	}
	source.TargetBitrateKbps = 3608
	source.TargetResolution = "720p"
	source.TargetAudioChannels = 1
	file := &models.MediaFile{ID: 42, FilePath: filepath.Join(t.TempDir(), "movie.mkv")}
	if err := os.WriteFile(file.FilePath, []byte("video"), 0600); err != nil {
		t.Fatal(err)
	}
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{ID: "play-1", UpstreamSessionID: "upstream-1", MediaSources: []PlaybackMediaSource{source}})
	h := &PlaybackHandler{playbackStore: store, fileResolver: testCompatFileResolver{file: file}, TranscodeDir: t.TempDir(), FFmpegPath: writeCompatTestFFmpeg(t), tm: playback.NewTranscodeManager()}
	h.sessionMgr = &testCompatSessionManager{sessions: map[string]*playback.Session{
		"upstream-1": {ID: "upstream-1", UserID: 7, ProfileID: "profile-1", MediaFileID: source.FileID, PlayMethod: playback.PlayTranscode},
	}}
	live, err := h.ensureTranscodeSession(t.Context(), "play-1", "upstream-1", source)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = live.Close() })
	opts := live.Opts()
	if !opts.SubtitleBurnIn || opts.SubtitleCodec != "hdmv_pgs_subtitle" || opts.SubtitleTrackIndex != 0 || opts.TargetBitrateKbps != 3608 || opts.TargetResolution != "720p" || opts.TargetAudioChannels != 1 {
		t.Fatalf("opts=%+v", opts)
	}
	persistedLocal, ok := store.Get("play-1")
	if !ok || persistedLocal.Recipe == nil || persistedLocal.Recipe.TargetResolution != "720p" {
		t.Fatalf("local recipe lost negotiated resolution: %+v", persistedLocal)
	}
	for _, constraint := range []string{"resolution", "bitrate"} {
		changed := source
		if constraint == "resolution" {
			changed.TargetResolution = "480p"
		} else {
			changed.TargetBitrateKbps = 1600
		}
		if compatRecipeMatchesSource(persistedLocal.Recipe, changed) {
			t.Fatalf("stale recipe accepted changed %s", constraint)
		}
		if stale, err := h.ensureTranscodeSession(t.Context(), "play-1", "upstream-1", changed); stale != nil || !errors.Is(err, errCompatRecipeSourceMismatch) {
			t.Fatalf("stale runtime reused after changed %s: session=%v err=%v", constraint, stale, err)
		}
	}
	var received transcodenode.TranscodeStartRequest
	node := fakeTranscodeNode(t, &received)
	remote, _, remoteStore := newRemoteTranscodeHandler(t, node.URL, &stubRecipeNodeStore{})
	remoteStore.Put(PlaybackSession{ID: "play-1", UpstreamSessionID: "upstream-1", MediaSources: []PlaybackMediaSource{source}})
	if err := remote.startRemoteTranscode(t.Context(), "play-1", "upstream-1", source, file, 0, node.URL); err != nil {
		t.Fatal(err)
	}
	if !received.SubtitleBurnIn || received.SubtitleCodec != "hdmv_pgs_subtitle" || received.SubtitleTrackIndex != 0 || received.TargetResolution != "720p" || received.TargetBitrateKbps != 3608 || received.TargetAudioChannels != 1 {
		t.Fatalf("remote=%+v", received)
	}
	persisted, _ := remoteStore.Get("play-1")
	if persisted.Recipe == nil || !persisted.Recipe.SubtitleBurnIn || persisted.Recipe.SubtitleCodec != "hdmv_pgs_subtitle" || persisted.Recipe.TargetResolution != "720p" || persisted.Recipe.TargetBitrateKbps != 3608 || persisted.Recipe.TargetAudioChannels != 1 {
		t.Fatalf("recipe=%+v", persisted.Recipe)
	}
}

func TestJSONSubtitleTimingWindow(t *testing.T) {
	for _, copyTimestamps := range []bool{false, true} {
		t.Run(strconv.FormatBool(copyTimestamps), func(t *testing.T) {
			r := httptest.NewRequest("GET", "/subtitle?EndPositionTicks=40000000&CopyTimestamps="+strconv.FormatBool(copyTimestamps), nil)
			route := chi.NewRouteContext()
			route.URLParams.Add("routeFormat", "js")
			route.URLParams.Add("routeStartPositionTicks", "20000000")
			r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, route))
			rr := httptest.NewRecorder()
			(&PlaybackHandler{}).deliverSubtitle(rr, r, "vtt", []byte("WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nfirst\n\n00:00:03.500 --> 00:00:06.000\nsecond\n\n00:00:07.000 --> 00:00:08.000\nlast\n"), 0)
			var response struct {
				TrackEvents []struct {
					Text                                 string
					StartPositionTicks, EndPositionTicks int64
				}
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			offset := int64(0)
			if copyTimestamps {
				offset = 20000000
			}
			if rr.Code != 200 || len(response.TrackEvents) != 2 || response.TrackEvents[0].Text != "first" || response.TrackEvents[0].StartPositionTicks != offset || response.TrackEvents[0].EndPositionTicks != offset+10000000 || response.TrackEvents[1].StartPositionTicks != offset+15000000 || response.TrackEvents[1].EndPositionTicks != offset+20000000 {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
		})
	}
}

// A windowed SRT response is SRT -> WebVTT -> SRT. The {\an8} placement that
// the WebVTT step turns into cue settings must come back as the SRT tag.
func TestWindowedSRTSubtitleKeepsAlignmentTag(t *testing.T) {
	r := httptest.NewRequest("GET", "/subtitle?StartPositionTicks=30000000", nil)
	route := chi.NewRouteContext()
	route.URLParams.Add("routeFormat", "srt")
	r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, route))
	rr := httptest.NewRecorder()
	(&PlaybackHandler{}).deliverSubtitle(rr, r, "srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nEarly\n\n2\n00:00:05,000 --> 00:00:06,000\n{\\an8}Later top\n"), 0)
	if want := "1\n00:00:02,000 --> 00:00:03,000\n{\\an8}Later top\n\n"; rr.Code != 200 || rr.Body.String() != want {
		t.Fatalf("status=%d body=%q, want %q", rr.Code, rr.Body.String(), want)
	}
}

// A cue line that contains an arrow stays cue text through the SRT conversion,
// so windowing never tries to parse it as a timestamp.
func TestWindowedSRTSubtitleKeepsArrowCueText(t *testing.T) {
	r := httptest.NewRequest("GET", "/subtitle?StartPositionTicks=5000000", nil)
	route := chi.NewRouteContext()
	route.URLParams.Add("routeFormat", "srt")
	r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, route))
	rr := httptest.NewRecorder()
	(&PlaybackHandler{}).deliverSubtitle(rr, r, "srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nMeet at 10:30. --> go now\n"), 0)
	if want := "1\n00:00:00,500 --> 00:00:01,500\nMeet at 10:30. --> go now\n\n"; rr.Code != 200 || rr.Body.String() != want {
		t.Fatalf("status=%d body=%q, want %q", rr.Code, rr.Body.String(), want)
	}
}

func TestJSONSubtitleTimingEmptyWindow(t *testing.T) {
	r := httptest.NewRequest("GET", "/subtitle?StartPositionTicks=90000000", nil)
	route := chi.NewRouteContext()
	route.URLParams.Add("routeFormat", "js")
	r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, route))
	rr := httptest.NewRecorder()
	(&PlaybackHandler{}).deliverSubtitle(rr, r, "vtt", []byte("WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nfirst\n"), 0)
	if rr.Code != 200 || strings.TrimSpace(rr.Body.String()) != `{"TrackEvents":[]}` {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestProgressiveRemuxChecksMP4OutputContainer(t *testing.T) {
	version := catalog.FileVersion{FileID: 42, Container: "mkv", CodecVideo: "h264", CodecAudio: "aac", Bitrate: 8000,
		VideoTracks: []models.VideoTrack{{Codec: "h264", Width: 1920, Height: 1080, Bitrate: 7500}}, AudioTracks: []models.AudioTrack{{Codec: "aac", Channels: 6}}}
	handler := &PlaybackHandler{codec: NewResourceIDCodec()}
	for _, tc := range []struct{ property, value string }{
		{"Width", "1280"}, {"AudioChannels", "2"},
	} {
		t.Run(tc.property, func(t *testing.T) {
			profile := DeviceProfile{DirectPlayProfiles: []DirectPlayProfile{{Type: "Video", Container: "mkv", VideoCodec: "h264", AudioCodec: "aac"}}, ContainerProfiles: []ContainerProfile{{Type: "Video", Container: "mp4", Conditions: []ProfileCondition{{Condition: "LessThanEqual", Property: tc.property, Value: tc.value, IsRequired: true}}}}}
			// Original MKV remains supported; restrictions apply to the delivered MP4.
			if !profile.SupportsDirectPlay(version) {
				t.Fatal("MP4 condition rejected original MKV")
			}
			if profile.SupportsDirectStream(version) || profile.SupportsVideoCodecForDirectStream(version) || profile.SupportsAudioCodecForDirectStream(version) {
				t.Fatal("progressive MP4 ignored output restriction")
			}
			source := handler.buildPlaybackSource("item", "play", version, profile, playbackInfoRequest{EnableDirectPlay: new(false), EnableTranscoding: new(false)}, true)
			if source.SupportsDirectStream || source.SupportsTranscoding {
				t.Fatalf("advertised unsupported remux: %+v", source)
			}
			profile.ContainerProfiles[0].Container = "mkv"
			if profile.SupportsDirectPlay(version) {
				t.Fatal("original MKV ignored source restriction")
			}
			source = handler.buildPlaybackSource("item", "play", version, profile, playbackInfoRequest{EnableDirectPlay: new(false), EnableTranscoding: new(false)}, true)
			if !source.SupportsDirectStream || source.HLSRemux {
				t.Fatalf("MKV restriction leaked into progressive MP4: %+v", source)
			}
		})
	}
}

func TestHLSAudioTranscodeChecksAdaptedOutputContainer(t *testing.T) {
	version := catalog.FileVersion{FileID: 42, Container: "mkv", CodecVideo: "h264", CodecAudio: "eac3",
		VideoTracks: []models.VideoTrack{{Codec: "h264", Width: 1920, Height: 1080}}, AudioTracks: []models.AudioTrack{{Codec: "eac3", Channels: 6}}}
	profile := DeviceProfile{DirectPlayProfiles: []DirectPlayProfile{{Type: "Video", Container: "mp4", VideoCodec: "h264", AudioCodec: "aac"}},
		TranscodingProfiles: []TranscodingProfile{{Type: "Video", Protocol: "hls", Container: "mp4", VideoCodec: "h264", AudioCodec: "aac"}},
		ContainerProfiles:   []ContainerProfile{{Type: "Video", Container: "mp4", Conditions: []ProfileCondition{{Condition: "LessThanEqual", Property: "AudioChannels", Value: "2", IsRequired: true}}}}}
	handler := &PlaybackHandler{codec: NewResourceIDCodec()}
	source := handler.buildPlaybackSource("item", "play", version, profile, playbackInfoRequest{}, true)
	if !source.SupportsTranscoding || !source.HLSRemux || !source.TranscodeAudio || source.TargetAudioChannels != 2 {
		t.Fatalf("AAC stereo HLS rejected by source surround channels: %+v", source)
	}
	profile.ContainerProfiles[0].Conditions = append(profile.ContainerProfiles[0].Conditions, ProfileCondition{Condition: "LessThanEqual", Property: "Width", Value: "1280", IsRequired: true})
	source = handler.buildPlaybackSource("item", "play", version, profile, playbackInfoRequest{}, true)
	if source.SupportsTranscoding || source.HLSRemux {
		t.Fatal("audio adaptation bypassed MP4 video dimension restriction")
	}
}

func TestProgressiveAndHLSCodecContainerScopes(t *testing.T) {
	version := catalog.FileVersion{Container: "mkv", CodecVideo: "h264", CodecAudio: "aac", VideoTracks: []models.VideoTrack{{Codec: "h264", Width: 1920, Height: 1080}}, AudioTracks: []models.AudioTrack{{Codec: "aac", Channels: 2}}}
	for _, container := range []string{"hls", "mp4"} {
		t.Run(container, func(t *testing.T) {
			profile := DeviceProfile{DirectPlayProfiles: []DirectPlayProfile{{Type: "Video"}}, TranscodingProfiles: []TranscodingProfile{{Type: "Video", Protocol: "hls", Container: "mp4", VideoCodec: "h264", AudioCodec: "aac"}}, CodecProfiles: []CodecProfile{{Type: "Video", Codec: "h264", Container: container, SubContainer: "mp4", Conditions: []ProfileCondition{{Condition: "LessThanEqual", Property: "Width", Value: "1280", IsRequired: true}}}}}
			if got := profile.SupportsVideoCodecForDirectStream(version); got != (container == "hls") {
				t.Fatalf("progressive support=%v for codec container=%s", got, container)
			}
			if profile.SupportsHLSRemuxForAudioStream(version, nil) {
				t.Fatal("HLS bypassed applicable output codec condition")
			}
			if !profile.SupportsDirectPlay(version) {
				t.Fatal("output codec condition rejected original MKV")
			}
		})
	}
}

// FFmpeg can't demux an index-only track, so it can't ride the stream or be
// burned in. The server's external delivery, which reads the index, is its
// only route, and a batch demux of the file's text tracks leaves it out.
func TestIndexOnlySubtitleIsDeliveredOnlyExternally(t *testing.T) {
	for _, tc := range []struct {
		name      string
		indexOnly bool
		profile   []SubtitleProfile
		external  bool
		burnIn    bool
	}{
		{"embed and external", true, []SubtitleProfile{{Format: "vtt", Method: "Embed"}, {Format: "vtt", Method: "External"}}, true, false},
		{"embed and external, readable track", false, []SubtitleProfile{{Format: "vtt", Method: "Embed"}, {Format: "vtt", Method: "External"}}, false, false},
		{"encode only", true, []SubtitleProfile{{Format: "vtt", Method: "Encode"}}, false, false},
		{"encode only, readable track", false, []SubtitleProfile{{Format: "vtt", Method: "Encode"}}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			version := testCompatVersion()
			version.SubtitleTracks = []catalog.VersionSubtitleTrack{{Index: 3, Codec: "webvtt", IndexOnly: tc.indexOnly}}
			source := testCompatSource(NewResourceIDCodec(), version)
			source.CanBurnSubtitle = true
			source.SelectedSubtitleStreamIndex = new(3)
			applyCompatSubtitleDelivery(&source, DeviceProfile{SubtitleProfiles: tc.profile}, false)
			if source.SubtitleDeliveries[3].External != tc.external || source.SubtitleBurnIn != tc.burnIn {
				t.Fatalf("delivery %+v, burn-in %v; want external %v, burn-in %v", source.SubtitleDeliveries[3], source.SubtitleBurnIn, tc.external, tc.burnIn)
			}
		})
	}
	file := &models.MediaFile{SubtitleTracks: []models.SubtitleTrack{{Codec: "webvtt", IndexOnly: true}, {Codec: "subrip"}}}
	if got := compatTextSubtitleTracks(file); len(got) != 1 || got[0].Ordinal != 1 {
		t.Fatalf("batch tracks = %+v, want only the SubRip track", got)
	}
}
