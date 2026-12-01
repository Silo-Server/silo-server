package chapterthumbs

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodepool/nodepooltest"
	"github.com/Silo-Server/silo-server/internal/nodesource"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// Only a failed node reservation means no extraction can run; undecodable
// data means this file cannot until it changes; anything else may pass,
// including a node's failure response for one file.
func TestExtractStillClassifiesFailures(t *testing.T) {
	for _, tt := range []struct {
		name   string
		reason string
		err    error
		want   error
	}{
		{"no node reserved", chapterThumbnailNodeUnavailableReason,
			wrapReason(chapterThumbnailNodeUnavailableReason, fmt.Errorf("%w for chapter thumbnail extraction", errNoTranscodeNode)), ErrExtractionUnavailable},
		{"capacity exhausted", chapterThumbnailNodeCapacityExhaustedReason,
			wrapReason(chapterThumbnailNodeCapacityExhaustedReason, fmt.Errorf("%w for chapter thumbnail extraction", errNoTranscodeNode)), ErrExtractionUnavailable},
		{"node response naming itself unavailable", chapterThumbnailNodeUnavailableReason, errors.New("remote 400"), nil},
		{"undecodable data", reasonDecodeInvalidData, errors.New("invalid data"), ErrUndecodableFile},
		{"hdr policy disabled reason wraps sentinel", reasonHDRPolicyDisabled, errors.New("hdr disabled"), ErrHDRDisabled},
		{"probe failure", reasonFFmpegProbeFailed, errors.New("probe"), nil},
	} {
		s := &Service{extractFrameFunc: func(context.Context, *models.MediaFile, float64, string) ([]byte, string, error) {
			return nil, tt.reason, tt.err
		}}
		_, err := s.ExtractStill(t.Context(), &models.MediaFile{}, 1)
		if err == nil {
			t.Fatalf("%s: no error", tt.name)
		}
		unavailable, undecodable, hdrDisabled := errors.Is(err, ErrExtractionUnavailable), errors.Is(err, ErrUndecodableFile), errors.Is(err, ErrHDRDisabled)
		if unavailable != errors.Is(tt.want, ErrExtractionUnavailable) || undecodable != errors.Is(tt.want, ErrUndecodableFile) || hdrDisabled != errors.Is(tt.want, ErrHDRDisabled) {
			t.Errorf("%s: err = %v, want class %v", tt.name, err, tt.want)
		}
	}
}

// A file whose every video track is over the pixel limit is refused before
// ffmpeg starts; one track under it is enough to extract.
func TestExtractStillRefusesOversizedFrames(t *testing.T) {
	for _, tt := range []struct {
		name   string
		tracks []models.VideoTrack
		want   error
	}{
		{"every track over the limit", []models.VideoTrack{{Width: 16000, Height: 16000}}, ErrUndecodableFile},
		{"one track under the limit", []models.VideoTrack{{Width: 3840, Height: 2160}, {Width: 16000, Height: 16000}}, nil},
	} {
		calls := 0
		s := &Service{extractFrameFunc: func(context.Context, *models.MediaFile, float64, string) ([]byte, string, error) {
			calls++
			return []byte("frame"), "", nil
		}}
		_, err := s.ExtractStill(t.Context(), &models.MediaFile{VideoTracks: tt.tracks}, 1)
		if tt.want != nil && (!errors.Is(err, tt.want) || calls != 0) {
			t.Errorf("%s: err = %v after %d extractions, want %v before any", tt.name, err, calls, tt.want)
		}
		if tt.want == nil && (err != nil || calls != 1) {
			t.Errorf("%s: err = %v after %d extractions, want one frame", tt.name, err, calls)
		}
	}
}

// ExtractStill respects playback.chapter_thumbnail_hdr_policy: HDR files are
// refused with ErrHDRDisabled when the policy is disabled, while SDR files
// still extract.
func TestExtractStillRespectsHDRPolicy(t *testing.T) {
	calls := 0
	s := &Service{
		settings: testSettingsReader{values: map[string]string{
			chapterThumbnailHDRPolicySetting: chapterThumbnailHDRPolicyDisabled,
		}},
		extractFrameFunc: func(context.Context, *models.MediaFile, float64, string) ([]byte, string, error) {
			calls++
			return []byte("frame"), "", nil
		},
	}

	hdrFile := &models.MediaFile{HDR: true, VideoTracks: []models.VideoTrack{{ColorTransfer: "smpte2084", ColorPrimaries: "bt2020", ColorSpace: "bt2020nc"}}}
	if _, err := s.ExtractStill(t.Context(), hdrFile, 5); !errors.Is(err, ErrHDRDisabled) || calls != 0 {
		t.Fatalf("HDR ExtractStill() = %v after %d calls, want ErrHDRDisabled before extraction", err, calls)
	}

	sdrFile := &models.MediaFile{VideoTracks: []models.VideoTrack{{ColorTransfer: "bt709"}}}
	if frame, err := s.ExtractStill(t.Context(), sdrFile, 5); err != nil || string(frame) != "frame" || calls != 1 {
		t.Fatalf("SDR ExtractStill() = %q, %v after %d calls, want frame", frame, err, calls)
	}
}

type fakeFileGranter struct{}

func (fakeFileGranter) ForFile(context.Context, int, *models.MediaFile) (string, error) {
	return "grant-token", nil
}

var _ nodesource.FileGranter = fakeFileGranter{}

// Remote extraction requests carry the classified ToneMapSource, target width
// (preview width for chapters, 0 for full-resolution stills), primary video
// bit depth, and AllowSoftwareToneMap setting.
func TestRemoteExtractPassesToneMapSourceWidthAndBitDepth(t *testing.T) {
	remote := &testRemoteFrameExtractor{data: []byte("jpeg")}
	pool := nodepooltest.NewTranscodePool()
	pool.SetNodes([]*nodepool.Node{{ID: 1, URL: "http://node-1", Enabled: true, Healthy: true}})
	settings := testSettingsReader{values: map[string]string{
		chapterThumbnailExecutionSetting:                 chapterThumbnailExecutionTranscodeOnly,
		chapterThumbnailHDRPolicySetting:                 chapterThumbnailHDRPolicyBestEffort,
		config.ChapterThumbnailSoftwareToneMapSettingKey: "false",
	}}
	s := &Service{
		settings:           settings,
		transcodePool:      pool,
		remoteReservations: &nodepool.Reservations{},
		remoteExtractor:    remote,
		nodeKeys:           nodeauthtest.NodeKey("secret"),
		sourceGrants:       fakeFileGranter{},
	}

	hlgFile := &models.MediaFile{
		FilePath: "/media/hlg.mkv",
		HDR:      true,
		VideoTracks: []models.VideoTrack{{
			BitDepth:       10,
			ColorTransfer:  "arib-std-b67",
			ColorPrimaries: "bt2020",
			ColorSpace:     "bt2020nc",
			ColorRange:     "tv",
		}},
	}
	if _, _, err := s.extractFrameAtWidth(t.Context(), hlgFile, 12.5, chapterThumbnailHDRPolicyBestEffort, 300); err != nil {
		t.Fatalf("chapter extract failed: %v", err)
	}
	// Legacy DV Profile 5 row without presence flags still resolves to SourceDolbyVision,
	// and omitted explicit BitDepth normalizes from PixelFormat/Profile.
	dv5Legacy := &models.MediaFile{
		FilePath:    "/media/dv5.mkv",
		HDR:         true,
		VideoTracks: []models.VideoTrack{{DolbyVision: "Dolby Vision", DVProfile: 5, PixelFormat: "yuv420p10le"}},
	}
	if _, err := s.ExtractStill(t.Context(), dv5Legacy, 30); err != nil {
		t.Fatalf("still extract failed: %v", err)
	}

	if len(remote.requests) != 2 {
		t.Fatalf("got %d remote requests, want 2", len(remote.requests))
	}
	chReq := remote.requests[0]
	if !chReq.ToneMap || chReq.ToneMapSource != tonemap.SourceHLG || chReq.AllowSoftwareToneMap || chReq.Width != 300 || chReq.VideoBitDepth != 10 {
		t.Fatalf("chapter remote request = %+v, want HLG tone map, AllowSoftware=false, Width=300, BitDepth=10", chReq)
	}
	stillReq := remote.requests[1]
	if !stillReq.ToneMap || stillReq.ToneMapSource != tonemap.SourceDolbyVision || stillReq.AllowSoftwareToneMap || stillReq.Width != 0 || stillReq.VideoBitDepth != 10 {
		t.Fatalf("still remote request = %+v, want DV5 tone map, AllowSoftware=false, Width=0, BitDepth=10", stillReq)
	}
}
