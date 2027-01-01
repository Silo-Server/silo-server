package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/directconn"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/naming"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodepool/nodepooltest"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/connectionstore"
	"github.com/Silo-Server/silo-server/internal/subtitles"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

func TestPlanStartV3PrefersDirectPlayVersion(t *testing.T) {
	runDirectVersionCasesV3(t, []directVersionCaseV3{
		{name: "video conversion"},
		{name: "TV starts in the final two seconds", wantPosition: 3595, change: func(req *playback.StartRequestV3, v versionPairV3) {
			v.source.Duration, v.sibling.Duration = 3600, 3597
			req.Origin, req.StartPosition = playback.PlayOriginTVV3, new(3598.0)
		}},
		{name: "TV keeps the scheduled end", wantPosition: 1797, change: func(req *playback.StartRequestV3, v versionPairV3) {
			v.source.Duration, v.sibling.Duration = 3600, 3597
			req.Origin, req.StartPosition = playback.PlayOriginTVV3, new(1800.0)
		}},
		{name: "library keeps the requested position", wantPosition: 1800, change: func(req *playback.StartRequestV3, v versionPairV3) {
			v.source.Duration, v.sibling.Duration = 3600, 3597
			req.StartPosition = new(1800.0)
		}},
		{name: "only the audio is converted", want: playback.PlayRemux, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.Bitrate, v.source.VideoTracks[0].Bitrate = 8_000, 8_000
			v.source.CodecAudio, v.source.AudioTracks[0].Codec = "ac3", "ac3"
		}},
		{name: "explicit quality", want: playback.PlayTranscode, change: func(req *playback.StartRequestV3, _ versionPairV3) {
			req.QualityPreference = "1080p"
		}},
		{name: "explicit version", want: playback.PlayTranscode, change: func(req *playback.StartRequestV3, _ versionPairV3) {
			req.AllowAlternateVersions = new(false)
		}},
		{name: "inaccessible sibling", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.sibling.MediaFolderID = 2
		}},
		{name: "another presentation part", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.sibling.PresentationPartIndex, v.sibling.PresentationPartTotal = 2, 2
		}},
		{name: "different runtime", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.sibling.Duration = v.source.Duration - 6
		}},
		{name: "start past the sibling's end", want: playback.PlayTranscode, change: func(req *playback.StartRequestV3, v versionPairV3) {
			req.StartPosition = new(float64(v.sibling.Duration + 1))
		}},
		{name: "unknown runtimes", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.Duration, v.sibling.Duration = 0, 0
		}},
		{name: "much lower bitrate", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.sibling.Bitrate, v.sibling.VideoTracks[0].Bitrate = 1_500, 1_500
		}},
		{name: "within the bandwidth budget", change: func(req *playback.StartRequestV3, _ versionPairV3) {
			req.BandwidthEstimateKbps = new(12_000)
		}},
		{name: "over the bandwidth budget", want: playback.PlayTranscode, change: func(req *playback.StartRequestV3, _ versionPairV3) {
			req.BandwidthEstimateKbps = new(9_000)
		}},
		{name: "sibling needs a remux", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.sibling.Container = "mkv"
		}},
		// The start fixture fails the test if planning this one probes tone mapping.
		{name: "HDR sibling the client can't play", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.sibling.CodecVideo = "hevc"
			track := &v.sibling.VideoTracks[0]
			track.Codec, track.Profile, track.Level, track.BitDepth = "hevc", "main 10", 120, 10
			track.VideoRange, track.VideoRangeType = "HDR", "HDR10"
		}},
		{name: "fewer channels than the conversion", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.AudioTracks[0].Channels, v.source.AudioTracks[0].Layout = 6, "5.1"
		}},
	})
}

func TestPlanStartV3PrefersDirectVersionKeepingTracks(t *testing.T) {
	runDirectVersionCasesV3(t, []directVersionCaseV3{
		{name: "another regional language", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.AudioTracks[0].Language, v.sibling.AudioTracks[0].Language = "es-419", "es-ES"
		}},
		{name: "regional language beside a bare one", change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.AudioTracks[0].Language = "en-US"
		}},
		{name: "one of two regional languages beside a bare one", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			british := v.source.AudioTracks[0]
			v.source.AudioTracks[0].Language, british.Language = "en-US", "en-GB"
			v.source.AudioTracks = append(v.source.AudioTracks, british)
		}},
		{name: "audio languages unknown", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.AudioTracks[0].Language, v.sibling.AudioTracks[0].Language = "", ""
		}},
		{name: "audio in multiple languages", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.AudioTracks[0].Language, v.sibling.AudioTracks[0].Language = "mul", "mul"
		}},
		{name: "selected subtitle's language stored as an older code", change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.sibling.ExternalSubtitles[0].Language = "en"
		}},
		{name: "only audio description on the sibling", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.sibling.AudioTracks[0].Title = "English Audio Description"
		}},
		{name: "same commentary", change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.AudioTracks[0].Title, v.sibling.AudioTracks[0].Title = "Director Commentary", "Director Commentary"
		}},
		{name: "another commentary", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.AudioTracks[0].Title, v.sibling.AudioTracks[0].Title = "Director Commentary", "Cast Commentary"
		}},
		{name: "audio description beside a commentary with the same shown title", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.AudioTracks[0].Title, v.source.AudioTracks[0].EmbeddedTitle = "English", "Audio Description"
			v.sibling.AudioTracks[0].Title, v.sibling.AudioTracks[0].EmbeddedTitle = "English", "Director Commentary"
		}},
		{name: "selected subtitle only for the hard of hearing", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.sibling.ExternalSubtitles = []models.ExternalSubtitle{{Language: "eng", Format: "vtt", HearingImpaired: true}}
		}},
		{name: "selected subtitle needs burn-in", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.sibling.ExternalSubtitles = nil
			v.sibling.SubtitleTracks = []models.SubtitleTrack{{Language: "eng", Codec: "hdmv_pgs_subtitle"}}
		}},
		{name: "subtitles off and none on the sibling", want: playback.PlayTranscode, change: func(req *playback.StartRequestV3, v versionPairV3) {
			req.SubtitleTrackIndex, v.sibling.ExternalSubtitles = nil, nil
		}},
		{name: "subtitles off and only forced on the sibling", want: playback.PlayTranscode, change: func(req *playback.StartRequestV3, v versionPairV3) {
			req.SubtitleTrackIndex = nil
			v.sibling.ExternalSubtitles = []models.ExternalSubtitle{{Language: "eng", Format: "vtt", Forced: true}}
		}},
		{name: "unselected forced subtitle missing", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.ExternalSubtitles = append(v.source.ExternalSubtitles, models.ExternalSubtitle{Language: "eng", Format: "vtt", Forced: true})
		}},
		{name: "unplayable forced subtitle missing", change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.SubtitleTracks = []models.SubtitleTrack{{Language: "eng", Codec: "arib_caption", Forced: true}}
		}},
		{name: "subtitles in other languages missing", change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.SubtitleTracks = []models.SubtitleTrack{{Language: "fre", Codec: "subrip"}, {Language: "ger", Codec: "subrip", Forced: true}, {Codec: "subrip", Forced: true}}
		}},
		{name: "unselected audio language missing", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.AudioTracks = append(v.source.AudioTracks, models.AudioTrack{Language: "de", Codec: "aac", Channels: 2, Layout: "stereo"})
		}},
	})
}

// When the server chose the audio, a sibling's track that can't stand in for the
// conversion doesn't rule out its other tracks in the language.
func TestPlanStartV3PrefersDirectVersionByEveryTrack(t *testing.T) {
	const theatrical, home = "Theatrical", "Home video"
	track := func(title string, channels int, layout string) models.AudioTrack {
		return models.AudioTrack{Language: "en", Codec: "aac", Title: title, Channels: channels, Layout: layout}
	}
	for _, tc := range []struct {
		name    string
		source  models.AudioTrack
		sibling []models.AudioTrack
		// clientSelects lets the client play any track of the original file.
		clientSelects bool
		fileID, audio int
	}{
		{name: "closest track has too few channels", source: track(theatrical, 6, "5.1"),
			sibling: []models.AudioTrack{track(theatrical, 2, "stereo"), track(home, 6, "5.1")}, clientSelects: true, fileID: 84, audio: 1},
		{name: "every track has too few channels", source: track(theatrical, 6, "5.1"),
			sibling: []models.AudioTrack{track(theatrical, 2, "stereo"), track(home, 2, "stereo")}, clientSelects: true, fileID: 42},
		{name: "closest track needs a remux", source: track(theatrical, 2, "stereo"),
			sibling: []models.AudioTrack{track(home, 2, "stereo"), track(theatrical, 2, "stereo")}, fileID: 84},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, sibling := videoConversionVersionsV3(t)
			source.AudioTracks, sibling.AudioTracks = []models.AudioTrack{tc.source}, tc.sibling
			source.AudioTracks[0].Default, sibling.AudioTracks[0].Default = true, true
			handler, req := videoConversionStartV3(t, source, sibling)
			deliveries := req.ClientPlaybackContext.Deliveries
			if original := deliveries[playback.DeliveryClassOriginalHTTPV3]; tc.clientSelects {
				original.ValidatedClaims = []string{playback.ClaimClientSelectedAudioTrackV3}
				deliveries[playback.DeliveryClassOriginalHTTPV3] = original
			}
			deliveries[playback.DeliveryClassProgressiveV3] = playback.DeliveryCapabilityV3{
				Enabled: true, SupportedOnDevice: true, Containers: []string{"mp4"}, VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac"},
			}
			planning := videoConversionPlanningV3(source)
			planning.serverAudio = true
			r := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(withSourceReachV3(t.Context()))
			planned, _ := handler.planStartV3(r, planning, req, source, source, 0)
			if planned.file.ID != tc.fileID || planned.audioIndex != tc.audio {
				t.Fatalf("planned track %d of file %d by %s, want track %d of file %d", planned.audioIndex, planned.file.ID, planned.result.PlayMethod, tc.audio, tc.fileID)
			}
			if tc.fileID == sibling.ID && planned.result.PlayMethod != playback.PlayDirect {
				t.Fatalf("the sibling plays by %s, want %s", planned.result.PlayMethod, playback.PlayDirect)
			}
		})
	}
}

// Subtitles alike in language and flags can hold different text, so the
// sibling must have the selected one and not just one like it.
func TestPlanStartV3PrefersDirectVersionKeepingSubtitle(t *testing.T) {
	const signs, full = "Signs & Songs", "Full Dialog"
	runDirectVersionCasesV3(t, []directVersionCaseV3{
		{name: "embedded title after another", subtitle: 1, change: func(req *playback.StartRequestV3, v versionPairV3) {
			req.SubtitleTrackIndex = new(1)
			embeddedTitlesV3(v.source, signs, full)
			embeddedTitlesV3(v.sibling, signs, full)
		}},
		{name: "external title after another", subtitle: 1, change: func(req *playback.StartRequestV3, v versionPairV3) {
			req.SubtitleTrackIndex, req.SubtitleTrackID = nil, playback.TrackIDV3(v.source.ID, "subtitle", 1)
			sidecarTitlesV3(v.source, signs, full)
			sidecarTitlesV3(v.sibling, signs, full)
		}},
		{name: "embedded title without a match", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			embeddedTitlesV3(v.source, full)
			embeddedTitlesV3(v.sibling, "", signs)
		}},
		{name: "external title without a match", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			sidecarTitlesV3(v.source, full)
			sidecarTitlesV3(v.sibling, "", signs)
		}},
		{name: "title on two of the sibling's tracks", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			embeddedTitlesV3(v.source, full)
			embeddedTitlesV3(v.sibling, full, full)
		}},
		{name: "title on two of the requested file's tracks", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			embeddedTitlesV3(v.source, full, full)
			embeddedTitlesV3(v.sibling, full)
		}},
		{name: "only track has another title", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			embeddedTitlesV3(v.source, full)
			embeddedTitlesV3(v.sibling, signs)
		}},
		{name: "one of several untitled", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			embeddedTitlesV3(v.source, "", signs)
			embeddedTitlesV3(v.sibling, "")
		}},
		{name: "only track titled on the requested file", change: func(_ *playback.StartRequestV3, v versionPairV3) {
			embeddedTitlesV3(v.source, full)
			embeddedTitlesV3(v.sibling, "")
		}},
		{name: "only track titled on the sibling", change: func(_ *playback.StartRequestV3, v versionPairV3) {
			embeddedTitlesV3(v.source, "")
			embeddedTitlesV3(v.sibling, full)
		}},
		{name: "codec labels cannot distinguish tracks", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			for _, file := range []*models.MediaFile{v.source, v.sibling} {
				embeddedTitlesV3(file, "SUBRIP", "ASS")
				file.SubtitleTracks[1].Codec = "ass"
			}
		}},
		{name: "single codec label is a missing title", change: func(_ *playback.StartRequestV3, v versionPairV3) {
			embeddedTitlesV3(v.source, "SUBRIP")
			embeddedTitlesV3(v.sibling, full)
		}},
		{name: "sidecars titled with their file names", change: func(_ *playback.StartRequestV3, v versionPairV3) {
			namedSidecarsV3(v.source, ".en")
			namedSidecarsV3(v.sibling, ".eng")
		}},
		{name: "sidecar describes different content", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			namedSidecarsV3(v.source, ".en.full-dialog")
			namedSidecarsV3(v.sibling, ".eng.signs-and-songs")
		}},
		{name: "sidecar descriptor uniquely matches", subtitle: 1, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			namedSidecarsV3(v.source, ".en.full-dialog", ".en.signs-and-songs")
			namedSidecarsV3(v.sibling, ".eng.signs-and-songs", ".FULL-DIALOG.eng")
		}},
		{name: "untagged embedded pair", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			for _, file := range []*models.MediaFile{v.source, v.sibling} {
				embeddedTitlesV3(file, "SUBRIP")
				file.SubtitleTracks[0].Language = ""
			}
		}},
		{name: "undetermined language with matching titles", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			for _, file := range []*models.MediaFile{v.source, v.sibling} {
				embeddedTitlesV3(file, full)
				file.SubtitleTracks[0].Language = "und"
			}
		}},
		{name: "multiple languages with matching titles", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			for _, file := range []*models.MediaFile{v.source, v.sibling} {
				embeddedTitlesV3(file, full)
				file.SubtitleTracks[0].Language = "mul"
			}
		}},
		{name: "untagged standalone sidecars with different languages", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			const description = ".Full-Dialogue" //nolint:misspell // Keep the reported subtitle filenames.
			standaloneSidecarV3(v.source, "English"+description)
			standaloneSidecarV3(v.sibling, "Spanish"+description)
		}},
	})
}

func TestPlanStartV3PrefersDirectVersionWithReadableSidecar(t *testing.T) {
	for _, tc := range []struct {
		name     string
		readable bool
		fileID   int
		method   playback.PlayMethod
	}{
		{name: "selected sidecar missing", fileID: 42, method: playback.PlayTranscode},
		{name: "selected sidecar readable", readable: true, fileID: 84, method: playback.PlayDirect},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, sibling := videoConversionVersionsV3(t)
			fullDialogSidecarV3(t, source, true)
			fullDialogSidecarV3(t, sibling, tc.readable)
			// The missing sidecar is irrelevant because the viewer selected Full Dialog.
			sibling.ExternalSubtitles = append(sibling.ExternalSubtitles, models.ExternalSubtitle{
				Path: filepath.Join(t.TempDir(), "movie.en.signs-and-songs.srt"), Language: "eng", Format: "srt", Title: "Signs & Songs",
			})
			handler, req := videoConversionStartV3(t, source, sibling)
			req.SubtitleTrackIndex = new(0)
			planned := planVideoConversionStartV3(t, withSourceReachV3(t.Context()), handler, req, source)
			plan := planned.result.Plan
			if plan.EffectiveMediaFileID != tc.fileID || planned.result.PlayMethod != tc.method {
				t.Fatalf("played file %d by %s, want file %d by %s", plan.EffectiveMediaFileID, planned.result.PlayMethod, tc.fileID, tc.method)
			}
			if track := plan.SelectedTracks.Subtitle; track == nil || track.ID != playback.TrackIDV3(tc.fileID, "subtitle", 0) {
				t.Fatalf("selected subtitle %+v, want Full Dialog on file %d", track, tc.fileID)
			}
		})
	}
}

func fullDialogSidecarV3(t *testing.T, file *models.MediaFile, readable bool) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "movie.en.full-dialog.srt")
	if readable {
		if err := os.WriteFile(path, []byte("1\n00:00:01,000 --> 00:00:02,000\nFull Dialog\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	file.ExternalSubtitles = []models.ExternalSubtitle{{Path: path, Language: "eng", Format: "srt", Title: "Full Dialog"}}
}

func standaloneSidecarV3(file *models.MediaFile, base string) {
	tags, _ := naming.SubtitleDescriptorTags(base)
	name := base + ".srt"
	video := filepath.Base(file.FilePath)
	stem := video[:len(video)-len(filepath.Ext(video))]
	file.SubtitleTracks = nil
	file.ExternalSubtitles = []models.ExternalSubtitle{{
		Path: filepath.Join(filepath.Dir(file.FilePath), "Subs", stem, name), Title: name, Format: "srt", Language: tags.Language,
	}}
}

// embeddedTitlesV3 gives file one English subtitle track per title and no others.
func embeddedTitlesV3(file *models.MediaFile, titles ...string) {
	file.ExternalSubtitles, file.SubtitleTracks = nil, nil
	for i, title := range titles {
		file.SubtitleTracks = append(file.SubtitleTracks, models.SubtitleTrack{Index: i + 2, Language: "eng", Codec: "subrip", Title: title})
	}
}

// sidecarTitlesV3 is embeddedTitlesV3 for sidecars.
func sidecarTitlesV3(file *models.MediaFile, titles ...string) {
	file.ExternalSubtitles, file.SubtitleTracks = nil, nil
	for i, title := range titles {
		file.ExternalSubtitles = append(file.ExternalSubtitles, models.ExternalSubtitle{Path: fmt.Sprintf("/media/%d.srt", i), Language: "eng", Format: "srt", Title: title})
	}
}

func namedSidecarsV3(file *models.MediaFile, suffixes ...string) {
	file.ExternalSubtitles, file.SubtitleTracks = nil, nil
	base := filepath.Base(file.FilePath)
	stem := base[:len(base)-len(filepath.Ext(base))]
	for _, suffix := range suffixes {
		name := stem + suffix + ".srt"
		file.ExternalSubtitles = append(file.ExternalSubtitles, models.ExternalSubtitle{
			Path: filepath.Join(filepath.Dir(file.FilePath), name), Language: "eng", Format: "srt", Title: name,
		})
	}
}

// versionPairV3 is the requested file, whose video the client needs converted,
// and an 8 Mbps sibling the client plays directly.
type versionPairV3 struct{ source, sibling *models.MediaFile }

type directVersionCaseV3 struct {
	name   string
	change func(*playback.StartRequestV3, versionPairV3)
	// want is how the requested file plays; empty means the sibling plays directly.
	want playback.PlayMethod
	// subtitle is the sibling's subtitle that must be selected when it plays.
	subtitle int
	// wantPosition checks a nonzero start on the selected sibling.
	wantPosition float64
}

// runDirectVersionCasesV3 plans an Auto start of each case's pair, with the
// only audio track and an external subtitle selected.
func runDirectVersionCasesV3(t *testing.T, cases []directVersionCaseV3) {
	t.Helper()
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			source, sibling := videoConversionVersionsV3(t)
			sibling.Duration -= 3
			for _, file := range []*models.MediaFile{source, sibling} {
				file.MediaFolderID = 1
				file.ExternalSubtitles = []models.ExternalSubtitle{{Language: "eng", Format: "vtt"}}
			}
			handler, req := videoConversionStartV3(t, source, sibling)
			req.AudioTrackIndex, req.SubtitleTrackIndex = new(0), new(0)
			if tt.change != nil {
				tt.change(&req, versionPairV3{source, sibling})
			}
			for i := range sibling.ExternalSubtitles {
				sub := &sibling.ExternalSubtitles[i]
				name := filepath.Base(sub.Path)
				if sub.Path == "" {
					name = "movie.en." + sub.Format
				}
				sub.Path = writePlaybackTestMediaFile(t, name)
			}
			ctx := access.SetScope(t.Context(), access.Scope{AllowedLibraryIDs: []int{1}})
			planned := planVideoConversionStartV3(t, ctx, handler, req, source)
			if tt.wantPosition != 0 {
				if planned.request.StartPosition == nil {
					t.Fatal("missing sibling start position")
				}
				if got := *planned.request.StartPosition; got != tt.wantPosition {
					t.Fatalf("sibling start = %v, want %v", got, tt.wantPosition)
				}
			}
			plan := planned.result.Plan
			t.Logf("requested file %d, plays file %d by %s", plan.RequestedMediaFileID, plan.EffectiveMediaFileID, planned.result.PlayMethod)
			if tt.want != "" {
				if plan.EffectiveMediaFileID != source.ID || planned.result.PlayMethod != tt.want {
					t.Fatalf("want file %d by %s", source.ID, tt.want)
				}
				return
			}
			if plan.EffectiveMediaFileID != sibling.ID || planned.result.PlayMethod != playback.PlayDirect {
				t.Fatalf("want file %d by %s", sibling.ID, playback.PlayDirect)
			}
			if tracks := plan.SelectedTracks; tracks.Audio == nil || tracks.Audio.ID != playback.TrackIDV3(sibling.ID, "audio", 0) ||
				tracks.Subtitle == nil || tracks.Subtitle.ID != playback.TrackIDV3(sibling.ID, "subtitle", tt.subtitle) {
				t.Fatalf("selected audio %+v and subtitle %+v, want the sibling's tracks 0 and %d", tracks.Audio, tracks.Subtitle, tt.subtitle)
			}
			if len(plan.AvailableQualities) < 2 {
				t.Fatalf("qualities = %+v, want the original and lower ones", plan.AvailableQualities)
			}
		})
	}
}

// A subtitle downloaded for the requested file belongs to that file, whatever
// the sibling has.
func TestPlanStartV3KeepsRequestedVersionForDownloadedSubtitle(t *testing.T) {
	source, sibling := videoConversionVersionsV3(t)
	handler, req := videoConversionStartV3(t, source, sibling)
	repo := newMockSubtitleRepoForHandler()
	repo.list = []subtitles.DownloadedSubtitle{
		{ID: 1, MediaFileID: source.ID, Language: "eng", Format: subtitles.FormatSRT, ReleaseName: "Movie"},
		{ID: 2, MediaFileID: sibling.ID, Language: "eng", Format: subtitles.FormatSRT, ReleaseName: "Movie", HearingImpaired: true},
	}
	handler.SubtitleRepo = perFileSubtitleRepoV3{repo}
	req.SubtitleTrackIndex = new(0)
	if planned := planVideoConversionStartV3(t, t.Context(), handler, req, source); planned.file.ID != source.ID {
		t.Fatalf("planned file %d, want %d with its downloaded subtitle", planned.file.ID, source.ID)
	}
}

// When direct play may only leave through a proxy and none can take it, the
// conversion plays: the API host may still serve that.
func TestPlanStartV3PrefersDirectVersionOnlyWithARoute(t *testing.T) {
	for _, tc := range []struct {
		name    string
		planner nodepool.SessionPlanner
		direct  bool
	}{
		{name: "no proxy pool"},
		{name: "no proxy available", planner: staticNodePlannerV3{}},
		{name: "proxy available", planner: staticNodePlannerV3{plan: nodepool.Plan{ProxyNode: directProxiesV3(1)[0]}}, direct: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, sibling := videoConversionVersionsV3(t)
			handler, req := videoConversionStartV3(t, source, sibling)
			handler.JWTSecret, handler.NodePlanner = "test-secret", tc.planner
			routing := config.DefaultPlaybackRoutingPolicy()
			routing.DirectPlayEgress = config.PlaybackEgressProxyOnly
			ctx := withPlaybackRoutingPolicySnapshotV3(t.Context(), routing)
			planned := planVideoConversionStartV3(t, ctx, handler, req, source)
			if direct := planned.file.ID == sibling.ID; direct != tc.direct {
				t.Fatalf("planned file %d by %s, want direct play %v", planned.file.ID, planned.result.PlayMethod, tc.direct)
			}
		})
	}
}

func TestBufferedRetryAlignsScheduledEndV3(t *testing.T) {
	source, sibling := videoConversionVersionsV3(t)
	source.Duration, sibling.Duration = 3600, 3597
	h, req := videoConversionStartV3(t, source, sibling)
	req.StartPosition, req.BandwidthCapKbps = new(3598.0), new(12000)
	p := videoConversionPlanningV3(source)
	req.AllowAlternateVersions = new(false)
	planned := planVideoConversionStartV3(t, t.Context(), h, req, source)
	p.sameTracksAs = &planned
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	if file, _, _ := h.lowerBufferedVersion(r, req, source, source, 0, &p); file.ID != source.ID {
		t.Fatal("library retry selected a version past its end")
	}
	req.Origin = playback.PlayOriginTVV3
	file, next, _ := h.lowerBufferedVersion(r, req, source, source, 0, &p)
	if file.ID != sibling.ID || next.StartPosition == nil || *next.StartPosition != 3595 {
		t.Fatalf("scheduled retry chose file %d at %v, want sibling %d at 3595", file.ID, next.StartPosition, sibling.ID)
	}
}

func enableVersionClientCacheV3(req *playback.StartRequestV3) {
	hls := req.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3]
	hls.Features = []string{playback.FeatureHLSClientCacheV3}
	req.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3] = hls
}

func TestStartPlaybackV2DirectVersionWithClientCache(t *testing.T) {
	for _, tc := range []struct {
		name string
		want playback.DeliveryV3
	}{
		{name: "cache the server's audio choice", want: playback.DeliveryRemuxHLSV3},
		{name: "keep the selected track when the copy is refused", want: playback.DeliveryOriginalHTTPV3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, sibling := videoConversionVersionsV3(t)
			_, req := videoConversionStartV3(t, source)
			enableVersionClientCacheV3(&req)
			handler := audioLimitsHandlerV3(playback.SessionLimits{}, source, source, sibling)
			cfg := playbackTestConfig(writePlaybackTestFFmpeg(t), t.TempDir())()
			cfg.Routing = config.DefaultPlaybackRoutingPolicy()
			if tc.want == playback.DeliveryOriginalHTTPV3 {
				req.AudioTrackIndex = new(0)
				// No worker can take the copy. The API host can still send the file.
				cfg.Routing.RemuxExecution = config.PlaybackExecutionWorkerOnly
			}
			handler.PlaybackConfig = func() config.PlaybackConfig { return cfg }
			presetLocalRegistryV3(handler, videoConversionRegistryV3())
			started, err := handler.StartPlaybackV2(newAuthorizedPlaybackContext(), PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation}, req)
			dropStartedSessionV3(t, handler, started)
			if err != nil || started.PlaybackPlan == nil {
				t.Fatalf("start failed: %v, terminal %+v", err, started.Terminal)
			}
			plan := started.PlaybackPlan
			if plan.EffectiveMediaFileID != sibling.ID || plan.Delivery != tc.want {
				t.Fatalf("played file %d by %s, want file %d by %s", plan.EffectiveMediaFileID, plan.Delivery, sibling.ID, tc.want)
			}
			if audio := plan.SelectedTracks.Audio; audio == nil || audio.ID != playback.TrackIDV3(sibling.ID, "audio", 0) {
				t.Fatalf("selected audio %+v, want the sibling's AAC track", audio)
			}
		})
	}
}

func TestStartPlaybackV2DirectVersionWithProxyGrant(t *testing.T) {
	for _, tc := range []struct {
		name            string
		store           recipeCardStoreV3
		wantDirect      bool
		directPath      bool
		savedProxyLimit bool
	}{
		{name: "missing"},
		{name: "disabled", store: &recordingRecipeCardStoreV3{disabled: true}},
		{name: "write fails", store: &recordingRecipeCardStoreV3{putErr: errors.New("grant store unavailable")}},
		{name: "write fails on pinned route", store: &recordingRecipeCardStoreV3{putErr: errors.New("grant store unavailable")}, directPath: true},
		{name: "write fails with saved proxy limit", store: &recordingRecipeCardStoreV3{putErr: errors.New("grant store unavailable")}, directPath: true, savedProxyLimit: true},
		{name: "working", store: &recordingRecipeCardStoreV3{}, wantDirect: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, sibling := videoConversionVersionsV3(t)
			_, req := videoConversionStartV3(t, source)
			req.ClientFeatures = append(req.ClientFeatures, playback.FeatureHeaderAuthenticatedMediaV3, playback.FeatureAuthorizedMediaOriginsV3)
			handler := proxyGrantVersionHandlerV3(t, tc.store, source, sibling)
			caller := PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation}
			ctx := newAuthorizedPlaybackContext()
			if tc.directPath {
				handler.DirectState = &directStateV3{enrolled: true, device: directconn.DeviceDirect{
					Policy: "automatic", APIReady: true, ConnectionKey: "direct:path-1", PathGeneration: 3,
				}}
				req.MediaTransport = playback.MediaTransportDirectV3
				caller.ConnectionDeviceID = "tv-1"
			}
			if tc.savedProxyLimit {
				req.ClientFeatures = append(req.ClientFeatures, playback.FeatureBufferingQualityV1)
				ctx = saveProxyVersionLimitV3(t, handler, &caller)
			}
			started, err := handler.StartPlaybackV2(ctx, caller, req)
			if started.SessionID != "" {
				t.Cleanup(func() { handler.tm.CloseTranscodeSession(started.SessionID, "") })
			}
			if err != nil || started.PlaybackPlan == nil {
				t.Fatalf("expected playable start, got error %v and terminal %+v", err, started.Terminal)
			}
			wantFile, wantDelivery := source.ID, playback.DeliveryTranscodeHLSV3
			if tc.wantDirect {
				wantFile, wantDelivery = sibling.ID, playback.DeliveryOriginalHTTPV3
			}
			if plan := started.PlaybackPlan; plan.EffectiveMediaFileID != wantFile || plan.Delivery != wantDelivery {
				t.Fatalf("played file %d by %s, want file %d by %s", plan.EffectiveMediaFileID, plan.Delivery, wantFile, wantDelivery)
			}
			if tc.directPath && started.PlaybackPlan.MediaTransport != playback.MediaTransportDirectV3 {
				t.Fatal("the fallback conversion should use the API host's direct path")
			}
			if tc.wantDirect {
				if grant, ok := tc.store.Get(t.Context(), started.SessionID); !ok || grant.InputPath != sibling.FilePath {
					t.Fatalf("played the sibling without its proxy grant")
				}
			}
		})
	}
}

func proxyGrantVersionHandlerV3(t *testing.T, store recipeCardStoreV3, source *models.MediaFile, siblings ...*models.MediaFile) *PlaybackHandler {
	t.Helper()
	// A failed alternative must release its only session slot before the conversion starts.
	handler := audioLimitsHandlerV3(playback.SessionLimits{MaxStreams: 1}, source, append([]*models.MediaFile{source}, siblings...)...)
	handler.ProxyGrantStore = store
	handler.NodePlanner = staticNodePlannerV3{plan: nodepool.Plan{ProxyNode: directProxiesV3(1)[0]}}
	presetLocalRegistryV3(handler, videoConversionRegistryV3())
	playbackConfig := playbackTestConfig(writePlaybackTestFFmpeg(t), t.TempDir())
	handler.PlaybackConfig = func() config.PlaybackConfig {
		cfg := playbackConfig()
		cfg.Routing = config.DefaultPlaybackRoutingPolicy()
		cfg.Routing.DirectPlayEgress = config.PlaybackEgressProxyOnly
		cfg.Routing.VideoTranscodeEgress = config.PlaybackEgressAPIOnly
		return cfg
	}
	return handler
}

func TestStartPlaybackV2RechecksDirectVersionOnProxyDB(t *testing.T) {
	const full, signs = "Full Dialog", "Signs & Songs"
	for _, tc := range []struct {
		name     string
		fail     bool
		noWorker bool
		fileID   int
		subtitle *int
		sidecars bool
		change   func(source, first, lower *models.MediaFile)
	}{
		{name: "a different sibling fits", fileID: 85},
		{name: "a different sibling fits after the HLS copy is refused", noWorker: true, fileID: 85},
		{name: "different sibling cannot obtain grant", fail: true, fileID: 42},
		{name: "same sibling retains the selected title", fileID: 84, subtitle: new(1), change: func(source, first, _ *models.MediaFile) {
			first.Bitrate, first.VideoTracks[0].Bitrate = 8_500, 8_500
			embeddedTitlesV3(source, full)
			embeddedTitlesV3(first, signs, full)
		}},
		{name: "different sibling has the wrong subtitle", fileID: 42, subtitle: new(0), change: func(source, first, lower *models.MediaFile) {
			embeddedTitlesV3(source, full)
			embeddedTitlesV3(first, full)
			embeddedTitlesV3(lower, signs)
		}},
		{name: "different sibling's selected sidecar is missing", fileID: 42, subtitle: new(0), sidecars: true},
		{name: "different sibling's selected sidecar is readable", fileID: 85, subtitle: new(0), sidecars: true},
		{name: "different sibling is below the conversion resolution", fileID: 42, change: func(_, _, lower *models.MediaFile) {
			lower.Resolution, lower.VideoTracks[0].Width, lower.VideoTracks[0].Height = "720p", 1280, 720
		}},
		{name: "neither sibling fits the proxy budget", fileID: 42, change: func(_, _, lower *models.MediaFile) {
			lower.Bitrate, lower.VideoTracks[0].Bitrate = 11_000, 11_000
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, first := videoConversionVersionsV3(t)
			first.Bitrate, first.VideoTracks[0].Bitrate = 14_000, 14_000
			lower := lowerAlternateFileV3(source)
			lower.ID, lower.AudioTracks = 85, first.AudioTracks
			if tc.change != nil {
				tc.change(source, first, lower)
			}
			if tc.sidecars {
				fullDialogSidecarV3(t, source, true)
				fullDialogSidecarV3(t, first, true)
				fullDialogSidecarV3(t, lower, tc.fileID == lower.ID)
			}
			_, req := videoConversionStartV3(t, source)
			if tc.subtitle != nil {
				req.SubtitleTrackIndex = new(0)
			}
			grants := &recordingRecipeCardStoreV3{}
			if tc.fail {
				grants.putErr = errors.New("grant store unavailable")
			}
			handler := proxyGrantVersionHandlerV3(t, grants, source, first, lower)
			if tc.noWorker {
				enableVersionClientCacheV3(&req)
				req.AudioTrackIndex = new(0)
				cfg := handler.PlaybackConfig()
				cfg.Routing.RemuxExecution = config.PlaybackExecutionWorkerOnly
				handler.PlaybackConfig = func() config.PlaybackConfig { return cfg }
			}
			ctx, caller := prepareVersionProxyStartV3(t, handler, &req)
			started, err := handler.StartPlaybackV2(ctx, caller, req)
			if started.SessionID != "" {
				t.Cleanup(func() { handler.tm.CloseTranscodeSession(started.SessionID, "") })
			}
			plan := started.PlaybackPlan
			if err != nil || plan == nil {
				t.Fatalf("want playable file %d, got error %v and terminal %+v", tc.fileID, err, started.Terminal)
			}
			if plan.EffectiveMediaFileID != tc.fileID {
				t.Fatalf("played file %d by %s, want file %d", plan.EffectiveMediaFileID, plan.Delivery, tc.fileID)
			}
			if tc.noWorker {
				if plan.Delivery != playback.DeliveryOriginalHTTPV3 || plan.MediaTransport != playback.MediaTransportRegularV3 {
					t.Fatalf("played by %s via %s, want HTTP through the proxy", plan.Delivery, plan.MediaTransport)
				}
				if audio := plan.SelectedTracks.Audio; audio == nil || audio.ID != playback.TrackIDV3(lower.ID, "audio", 0) {
					t.Fatalf("selected audio %+v, want the lower sibling's AAC track", audio)
				}
			}
			if tc.fileID == source.ID && (plan.Delivery != playback.DeliveryTranscodeHLSV3 || plan.MediaTransport != playback.MediaTransportDirectV3) {
				t.Fatalf("original played by %s via %s, want conversion over the API host's direct path", plan.Delivery, plan.MediaTransport)
			}
			if tc.subtitle != nil {
				want := playback.TrackIDV3(tc.fileID, "subtitle", *tc.subtitle)
				if track := plan.SelectedTracks.Subtitle; track == nil || track.ID != want {
					t.Fatalf("selected subtitle %+v, want %s", track, want)
				}
			}
		})
	}
}

// A stop that lands while the direct version's route is prepared is final: it
// must not start the conversion instead.
func TestStartPlaybackV2StopEndsDirectVersionStart(t *testing.T) {
	source, sibling := videoConversionVersionsV3(t)
	_, req := videoConversionStartV3(t, source)
	req.ClientFeatures = append(req.ClientFeatures, playback.FeatureHeaderAuthenticatedMediaV3, playback.FeatureAuthorizedMediaOriginsV3)
	handler := proxyGrantVersionHandlerV3(t, &recordingRecipeCardStoreV3{}, source, sibling)
	sessions, stopped := handler.sessionMgr.(*playback.SessionManager), 0
	handler.beforeIdentityLifecycleLockV3 = func() {
		for _, session := range sessions.GetUserSessions(1) {
			if session.MediaFileID != sibling.ID {
				t.Errorf("preparing file %d, want %d", session.MediaFileID, sibling.ID)
			}
			if err := handler.stopPlaybackSessionByID(t.Context(), session.ID, ""); err != nil {
				t.Error(err)
			}
			stopped++
		}
	}
	started, err := handler.StartPlaybackV2(newAuthorizedPlaybackContext(), PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation}, req)
	if started.SessionID != "" {
		t.Cleanup(func() { handler.tm.CloseTranscodeSession(started.SessionID, "") })
	}
	if stopped != 1 {
		t.Fatalf("stopped %d sessions, want 1", stopped)
	}
	if err != nil || started.PlaybackPlan != nil || started.Terminal == nil || started.Terminal.Reason != terminalSessionExpiredV3 {
		t.Fatalf("stopped start returned plan %+v, terminal %+v, error %v; want %s", started.PlaybackPlan, started.Terminal, err, terminalSessionExpiredV3)
	}
	if live := sessions.GetUserSessions(1); len(live) != 0 {
		t.Fatalf("%d sessions live after the stop", len(live))
	}
}

// When no direct version fits the proxy the conversion needs, a lower original
// within the proxy's budget still replaces the conversion, but only with the
// same tracks.
func TestStartPlaybackV2KeepsTracksWhenConversionUsesProxyDB(t *testing.T) {
	const full, signs = "Full Dialog", "Signs & Songs"
	lowerResolution := func(lower *models.MediaFile) {
		lower.Resolution, lower.VideoTracks[0].Width, lower.VideoTracks[0].Height = "720p", 1280, 720
	}
	for _, tc := range []struct {
		name     string
		atLimit  bool
		change   func(lower *models.MediaFile)
		fileID   int // 0 when the start is refused at the transcode limit
		subtitle int
	}{
		{name: "wrong subtitle", fileID: 42, change: func(lower *models.MediaFile) { embeddedTitlesV3(lower, signs) }},
		{name: "wrong subtitle at a lower resolution", fileID: 42, change: func(lower *models.MediaFile) {
			lowerResolution(lower)
			embeddedTitlesV3(lower, signs)
		}},
		{name: "wrong subtitle at the transcode limit", atLimit: true, change: func(lower *models.MediaFile) {
			lowerResolution(lower)
			embeddedTitlesV3(lower, signs)
		}},
		{name: "missing sidecar at a lower resolution", fileID: 42, change: func(lower *models.MediaFile) {
			lowerResolution(lower)
			fullDialogSidecarV3(t, lower, false)
		}},
		{name: "other audio language at a lower resolution", fileID: 42, change: func(lower *models.MediaFile) {
			lowerResolution(lower)
			embeddedTitlesV3(lower, full)
			lower.AudioTracks = []models.AudioTrack{{Language: "fr", Codec: "aac", Channels: 2, Layout: "stereo", Default: true}}
		}},
		{name: "same tracks at the transcode limit", atLimit: true, fileID: 85, subtitle: 1, change: func(lower *models.MediaFile) {
			lowerResolution(lower)
			embeddedTitlesV3(lower, signs, full)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, first := videoConversionVersionsV3(t)
			first.Bitrate, first.VideoTracks[0].Bitrate = 14_000, 14_000
			lower := lowerAlternateFileV3(source)
			lower.ID, lower.AudioTracks = 85, first.AudioTracks
			embeddedTitlesV3(source, full)
			embeddedTitlesV3(first, full)
			tc.change(lower)
			_, req := videoConversionStartV3(t, source)
			req.SubtitleTrackIndex = new(0)

			handler := proxyGrantVersionHandlerV3(t, &recordingRecipeCardStoreV3{}, source, first, lower)
			node := remoteTranscodeNodeStubV3(t)
			proxies := nodepool.NewProxyPool()
			proxy := &nodepool.Node{ID: 52, URL: "http://proxy-1.example", Enabled: true, Healthy: true}
			proxies.SetNodes([]*nodepool.Node{proxy})
			workers := nodepooltest.NewTranscodePool()
			workers.SetNodes([]*nodepool.Node{{ID: 53, URL: node.URL, Enabled: true, Healthy: true}})
			handler.NodePlanner = nodepool.NewPlanner(proxies, workers)
			initialConfig := handler.PlaybackConfig
			handler.PlaybackConfig = func() config.PlaybackConfig {
				cfg := initialConfig()
				cfg.Routing.VideoTranscodeEgress = config.PlaybackEgressProxyOnly
				return cfg
			}
			ctx, caller := prepareVersionProxyStartV3(t, handler, &req)
			if tc.atLimit {
				handler.sessionMgr.(*playback.SessionManager).SetLimitProvider(func(context.Context, int) (playback.SessionLimits, error) {
					return playback.SessionLimits{MaxStreams: 2, MaxTranscodes: 1}, nil
				})
				if _, err := handler.sessionMgr.StartSession(caller.UserID, caller.ProfileID, 999, playback.PlayTranscode, false); err != nil {
					t.Fatal(err)
				}
			}
			started, err := handler.StartPlaybackV2(ctx, caller, req)
			if started.SessionID != "" {
				t.Cleanup(func() { _ = handler.dropLiveSession(context.WithoutCancel(t.Context()), started.SessionID, false) })
			}
			if tc.fileID == 0 {
				if err != nil || started.Terminal == nil || started.Terminal.Reason != transcodeLimitReachedReasonV3 {
					t.Fatalf("got plan %+v, terminal %+v, error %v; want %s", started.PlaybackPlan, started.Terminal, err, transcodeLimitReachedReasonV3)
				}
				return
			}
			if err != nil || started.PlaybackPlan == nil {
				t.Fatalf("start failed: %v, terminal %+v", err, started.Terminal)
			}
			delivery := playback.DeliveryTranscodeHLSV3
			if tc.fileID == lower.ID {
				delivery = playback.DeliveryOriginalHTTPV3
			}
			plan := started.PlaybackPlan
			if plan.EffectiveMediaFileID != tc.fileID || plan.Delivery != delivery || urlOriginV3(plan.Stream.URL) != proxy.URL {
				t.Fatalf("played file %d by %s via %q, want file %d by %s via %q", plan.EffectiveMediaFileID, plan.Delivery, urlOriginV3(plan.Stream.URL), tc.fileID, delivery, proxy.URL)
			}
			if track := plan.SelectedTracks.Subtitle; track == nil || track.ID != playback.TrackIDV3(tc.fileID, "subtitle", tc.subtitle) {
				t.Fatalf("selected subtitle %+v, want track %d of file %d", track, tc.subtitle, tc.fileID)
			}
			record, err := handler.PlanStoreV3.GetAttemptByPlaybackAttemptID(t.Context(), req.PlaybackAttemptID)
			if err != nil || !record.NormalizedRequest.AllowsAlternateVersions() {
				t.Fatalf("the attempt should retain the viewer's version preference for future replans: %v", err)
			}
		})
	}
}

type versionProxyCapacityPlannerV3 struct {
	proxy *nodepool.Node
}

func (versionProxyCapacityPlannerV3) PlanSession(string, string, bool, int) nodepool.Plan {
	return nodepool.Plan{}
}

func (p versionProxyCapacityPlannerV3) PlanRoute(req nodepool.RouteRequest) nodepool.Plan {
	if req.NeedsProxy && req.EstimatedBitrateKbps <= 8_500 && (req.ProxyEligible == nil || req.ProxyEligible(p.proxy)) {
		return nodepool.Plan{ProxyNode: p.proxy}
	}
	return nodepool.Plan{}
}

func TestStartPlaybackV2ChecksEverySiblingAgainstProxyCapacityDB(t *testing.T) {
	for _, egress := range []config.PlaybackEgressPreference{config.PlaybackEgressProxyOnly, config.PlaybackEgressPreferProxy} {
		t.Run(string(egress), func(t *testing.T) {
			source, fitting := videoConversionVersionsV3(t)
			source.Bitrate, source.VideoTracks[0].Bitrate, source.VideoTracks[0].Level = 7_000, 7_000, 51
			oversized := lowerAlternateFileV3(source)
			oversized.ID, oversized.Bitrate, oversized.VideoTracks[0].Bitrate = 85, 9_400, 9_400
			oversized.AudioTracks = fitting.AudioTracks
			_, req := videoConversionStartV3(t, source)
			grants := &recordingRecipeCardStoreV3{}
			handler := proxyGrantVersionHandlerV3(t, grants, source, oversized, fitting)
			proxy := directProxiesV3(1)[0]
			handler.NodePlanner = versionProxyCapacityPlannerV3{proxy: proxy}
			initialConfig := handler.PlaybackConfig
			handler.PlaybackConfig = func() config.PlaybackConfig {
				cfg := initialConfig()
				cfg.Routing.DirectPlayEgress = egress
				return cfg
			}
			ctx, caller := prepareVersionProxyStartV3(t, handler, &req)
			if err := handler.Connections.Observe(ctx, caller.UserID, caller.ConnectionDeviceID, versionDirectConnectionKeyV3, 10_000); err != nil {
				t.Fatal(err)
			}
			started, err := handler.StartPlaybackV2(ctx, caller, req)
			if started.SessionID != "" {
				t.Cleanup(func() { _ = handler.dropLiveSession(context.WithoutCancel(t.Context()), started.SessionID, false) })
			}
			if err != nil || started.PlaybackPlan == nil {
				t.Fatalf("start failed: %v, terminal %+v", err, started.Terminal)
			}
			plan := started.PlaybackPlan
			if plan.EffectiveMediaFileID != fitting.ID || plan.Delivery != playback.DeliveryOriginalHTTPV3 || urlOriginV3(plan.Stream.URL) != proxy.URL {
				t.Fatalf("played file %d by %s via %q, want file %d by original HTTP via %q", plan.EffectiveMediaFileID, plan.Delivery, urlOriginV3(plan.Stream.URL), fitting.ID, proxy.URL)
			}
			if _, ok := grants.Get(t.Context(), started.SessionID); !ok {
				t.Fatal("missing grant for the proxy start")
			}
		})
	}
}

const versionDirectConnectionKeyV3 = "direct:path-1"

func prepareVersionProxyStartV3(t *testing.T, handler *PlaybackHandler, req *playback.StartRequestV3) (context.Context, PlaybackCaller) {
	t.Helper()
	req.ClientFeatures = append(req.ClientFeatures, playback.FeatureHeaderAuthenticatedMediaV3, playback.FeatureAuthorizedMediaOriginsV3, playback.FeatureBufferingQualityV1)
	req.MediaTransport = playback.MediaTransportDirectV3
	handler.DirectState = &directStateV3{enrolled: true, device: directconn.DeviceDirect{
		Policy: "automatic", APIReady: true, ConnectionKey: versionDirectConnectionKeyV3, PathGeneration: 3,
	}}
	caller := PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation, ConnectionDeviceID: "tv-1"}
	ctx := saveProxyVersionLimitV3(t, handler, &caller)
	return ctx, caller
}

func saveProxyVersionLimitV3(t *testing.T, handler *PlaybackHandler, caller *PlaybackCaller) context.Context {
	t.Helper()
	pool := connectionTestPool(t)
	if err := pool.QueryRow(t.Context(), `INSERT INTO users(username, role) VALUES ($1, 'user') RETURNING id`,
		fmt.Sprintf("proxy-version-%d", time.Now().UnixNano())).Scan(&caller.UserID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.WithoutCancel(t.Context()), `DELETE FROM users WHERE id = $1`, caller.UserID)
	})
	handler.JWTSecret = "proxy-version-test"
	handler.Connections = &connectionstore.Store{Pool: pool}
	ctx := apimw.SetClaims(newAuthorizedPlaybackContext(), &auth.Claims{UserID: caller.UserID, Role: "user", TokenType: auth.TokenTypeAccess})
	ctx = clientip.SetContext(ctx, "203.0.113.7")
	key, _ := connectionstore.Key(ctx, handler.JWTSecret, connectionstore.ClassRegular, "")
	if key == "" {
		t.Fatal("expected a regular connection key")
	}
	if err := handler.Connections.Observe(ctx, caller.UserID, caller.ConnectionDeviceID, key, 12_000); err != nil {
		t.Fatal(err)
	}
	return ctx
}

// A start already moved to another file, by the bandwidth search or by resuming
// a later part, keeps it.
func TestPlanStartV3KeepsAnAlreadyChosenVersion(t *testing.T) {
	requested, sibling := videoConversionVersionsV3(t)
	chosen := *requested
	chosen.ID = 43
	handler, req := videoConversionStartV3(t, requested, &chosen, sibling)
	planned, _ := handler.planStartV3(httptest.NewRequest(http.MethodPost, "/", nil), videoConversionPlanningV3(requested), req, requested, &chosen, 0)
	if planned.file.ID != chosen.ID || planned.result.PlayMethod != playback.PlayTranscode {
		t.Fatalf("planned file %d by %s, want %d by %s", planned.file.ID, planned.result.PlayMethod, chosen.ID, playback.PlayTranscode)
	}
}

// The requested file already plays, so the start passes over a version that
// needs a metadata repair or sits on an offline drive for one that is ready.
func TestPlanStartV3PrefersOnlyReadyDirectVersions(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct {
		name  string
		block func(*models.MediaFile)
	}{
		{"metadata needs a probe", func(file *models.MediaFile) { file.ProbeSource = "" }},
		{"drive is offline", func(file *models.MediaFile) { file.FilePath = filepath.Join(root, "unmounted", "movie.mp4") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, blocked := videoConversionVersionsV3(t)
			blocked.ProbeSource, blocked.ProbeUpdatedAt = "local", new(time.Now())
			blocked.Chapters, blocked.VideoTracks[0].ColorRange = []models.MediaChapter{}, "tv"
			ready := lowerAlternateFileV3(blocked)
			ready.ID, ready.Bitrate = 85, 7_000
			tc.block(blocked)
			handler, req := videoConversionStartV3(t, source, blocked, ready)
			handler.ProbeEnsurer = repairingProbeEnsurer{}
			planned := planVideoConversionStartV3(t, withSourceReachV3(t.Context()), handler, req, source)
			if planned.file.ID != ready.ID || planned.result.PlayMethod != playback.PlayDirect {
				t.Fatalf("planned file %d by %s, want %d by %s", planned.file.ID, planned.result.PlayMethod, ready.ID, playback.PlayDirect)
			}
		})
	}
}

// A version its stored metadata already rules out isn't looked for on disk,
// so its offline drive costs the start nothing.
func TestPlanStartV3ChecksOnlyEligibleDirectVersionsOnDisk(t *testing.T) {
	source, lower := videoConversionVersionsV3(t)
	lower.VideoTracks[0].Width, lower.VideoTracks[0].Height = 854, 480
	lower.FilePath = filepath.Join(t.TempDir(), "unmounted", "movie.mp4")
	handler, req := videoConversionStartV3(t, source, lower)
	ctx := withSourceReachV3(t.Context())
	planVideoConversionStartV3(t, ctx, handler, req, source)
	if sourceOutOfReachV3(ctx, lower) {
		t.Fatal("the start looked for a version it could not choose")
	}
}

// A start that named no audio track plays a sibling's other track in the same
// language when only that one plays as it is, and later replans remember it,
// whether compatibility or the bandwidth budget chose the sibling.
func TestStartPlaybackV2RefinesAudioOnDirectVersion(t *testing.T) {
	for _, tc := range []struct {
		name         string
		estimateKbps *int
		language     string
		// otherRegion puts an AAC track in another region's language first.
		otherRegion string
		audio       int
	}{
		{name: "no estimate", language: "en"},
		{name: "bandwidth estimate", language: "en", estimateKbps: new(12_000)},
		{name: "beside another region", language: "es-419", otherRegion: "es-ES", audio: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, sibling := languageVersionV3(t, 42, 32_000, tc.language, "ac3"), languageVersionV3(t, 84, 8_000, tc.language, "aac")
			sibling.AudioTracks = append(sibling.AudioTracks, models.AudioTrack{Language: tc.language, Codec: "ac3", Channels: 2, Layout: "stereo"})
			if tc.otherRegion != "" {
				other := sibling.AudioTracks[0]
				other.Language = tc.otherRegion
				sibling.AudioTracks = append([]models.AudioTrack{other}, sibling.AudioTracks...)
			}
			_, request := videoConversionStartV3(t, source)
			original := request.ClientPlaybackContext.Deliveries[playback.DeliveryClassOriginalHTTPV3]
			original.ValidatedClaims = []string{playback.ClaimClientSelectedAudioTrackV3}
			request.ClientPlaybackContext.Deliveries[playback.DeliveryClassOriginalHTTPV3] = original
			request.BandwidthEstimateKbps = tc.estimateKbps
			handler := audioLimitsHandlerV3(playback.SessionLimits{}, source, source, sibling)
			presetLocalRegistryV3(handler, videoConversionRegistryV3())
			played, err := handler.StartPlaybackV2(newAuthorizedPlaybackContext(), PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation}, request)
			if err != nil {
				t.Fatalf("start: %v", err)
			}
			plan := played.PlaybackPlan
			if plan == nil {
				t.Fatalf("expected a playable plan, got terminal %+v", played.Terminal)
			}
			if plan.EffectiveMediaFileID != sibling.ID || plan.SelectedTracks.Audio == nil ||
				plan.SelectedTracks.Audio.ID != playback.TrackIDV3(sibling.ID, "audio", tc.audio) {
				t.Fatalf("played file %d with audio %+v, want AAC track %d of file %d", plan.EffectiveMediaFileID, plan.SelectedTracks.Audio, tc.audio, sibling.ID)
			}
			record, err := handler.PlanStoreV3.GetAttemptByPlaybackAttemptID(t.Context(), request.PlaybackAttemptID)
			if err != nil || record.DesiredTracks == nil {
				t.Fatalf("attempt = %+v, err = %v, want its desired tracks", record, err)
			}
			if got := record.DesiredTracks.AlternateAudio; got == nil || got.FileID != sibling.ID || got.Index != tc.audio {
				t.Fatalf("remembered audio = %+v, want track %d of file %d", got, tc.audio, sibling.ID)
			}
		})
	}
}

// videoConversionVersionsV3 is a 32 Mbps file the start fixture's client needs
// converted, and an 8 Mbps version (ID 84) it plays directly.
func videoConversionVersionsV3(t *testing.T) (source, sibling *models.MediaFile) {
	t.Helper()
	source = languageVersionV3(t, 42, 32_000, "eng", "aac")
	sibling = lowerAlternateFileV3(source)
	sibling.AudioTracks = []models.AudioTrack{{Language: "en", Codec: "aac", Channels: 2, Layout: "stereo", Default: true}}
	return source, sibling
}

func languageVersionV3(t *testing.T, id, rate int, language, codec string) *models.MediaFile {
	t.Helper()
	file := v3HandlerFixtureFile(t)
	file.ID, file.Bitrate, file.VideoTracks[0].Bitrate = id, rate, rate
	file.CodecAudio, file.AudioTracks[0].Codec, file.AudioTracks[0].Language = codec, codec, language
	return file
}

// perFileSubtitleRepoV3 lists only the downloads of the file asked for.
type perFileSubtitleRepoV3 struct{ *handlerMockSubtitleRepo }

func (m perFileSubtitleRepoV3) ListDownloadedSubtitles(_ context.Context, fileID int) ([]subtitles.DownloadedSubtitle, error) {
	return slices.DeleteFunc(slices.Clone(m.list), func(row subtitles.DownloadedSubtitle) bool { return row.MediaFileID != fileID }), nil
}

func videoConversionRegistryV3() *playback.TransformationRegistryV3 {
	return playback.NewTransformationRegistryV3([]playback.TransformationSpecV3{
		{Name: playback.TransformationAudioToAACV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3, Available: true},
		{Name: playback.TransformationVideoToH264V3, RecipeVersion: playback.TransformationVideoToH264RecipeVersionV3, Available: true},
	})
}

// videoConversionStartV3 is an Auto start of source beside siblings. It fails
// the test on any tone-map check.
func videoConversionStartV3(t *testing.T, source *models.MediaFile, siblings ...*models.MediaFile) (*PlaybackHandler, playback.StartRequestV3) {
	t.Helper()
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	handler.PlaybackConfig = playbackTestConfig("", "")
	handler.v3ToneMapProbe = func(context.Context, string, string, string) (tonemap.ProbeResult, error) {
		t.Error("the start checked tone mapping")
		return tonemap.ProbeResult{}, nil
	}
	presetLocalRegistryV3(handler, videoConversionRegistryV3())
	handler.FileVersionFetcher = testPlaybackFileVersionFetcher{byContent: map[string][]*models.MediaFile{
		source.ContentID: append([]*models.MediaFile{source}, siblings...),
	}}
	req := v3HandlerStartRequest()
	req.QualityPreference = playback.QualityAutoV3
	req.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3] = playback.DeliveryCapabilityV3{
		Enabled: true, SupportedOnDevice: true, Containers: []string{"hls"},
		VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac"},
		Subtitles: playback.DeliverySubtitleCapabilitiesV3{SidecarText: true},
	}
	return handler, req
}

func videoConversionPlanningV3(requested *models.MediaFile) planningV3 {
	return planningV3{plannerRequestedFile: requested, settings: playback.PlannerSettingsV3{TranscodeEnabled: true, HardwareToneMapEnabled: true}}
}

// planVideoConversionStartV3 plans a start of source and returns the version chosen.
func planVideoConversionStartV3(t *testing.T, ctx context.Context, handler *PlaybackHandler, req playback.StartRequestV3, source *models.MediaFile) alternateCandidateV3 {
	t.Helper()
	planned, warnings := handler.planStartV3(httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx), videoConversionPlanningV3(source), req, source, source, 0)
	if planned.result.Plan == nil || len(warnings) != 0 {
		t.Fatalf("want a playable plan without warnings, got terminal %+v and %+v", planned.result.Terminal, warnings)
	}
	return planned
}
