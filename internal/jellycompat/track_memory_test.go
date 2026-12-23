package jellycompat

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type recordingTrackPreferences struct {
	// mu guards the fields below; a report writes audio and subtitles at once.
	mu        sync.Mutex
	audio     []userstore.AudioPreference
	subtitles []userstore.SubtitlePreference
	attempts  int
	fail      error
	// beforeSubtitleWrite runs once inside the next subtitle write, before it
	// lands, to interleave another report.
	beforeSubtitleWrite func()
}

func (r *recordingTrackPreferences) SetAudioPreference(_ context.Context, userID int, pref userstore.AudioPreference) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.attempts++
	if userID != 1 {
		return fmt.Errorf("user %d, want 1", userID)
	}
	if r.fail != nil {
		return r.fail
	}
	r.audio = append(r.audio, pref)
	return nil
}

func (r *recordingTrackPreferences) SetSubtitlePreferenceCanonical(_ context.Context, userID int, pref userstore.SubtitlePreference) error {
	r.mu.Lock()
	before := r.beforeSubtitleWrite
	r.beforeSubtitleWrite = nil
	r.mu.Unlock()
	if before != nil {
		before()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.attempts++
	if userID != 1 {
		return fmt.Errorf("user %d, want 1", userID)
	}
	if r.fail != nil {
		return r.fail
	}
	r.subtitles = append(r.subtitles, pref)
	return nil
}

// Stream indexes of trackMemoryVersion as PlaybackInfo advertises them.
const (
	trackMemoryJapaneseAudio  = 1
	trackMemoryEnglishAudio   = 2
	trackMemoryForcedSubtitle = 3
	trackMemorySDHSubtitle    = 5
)

func trackMemoryVersion() catalog.FileVersion {
	return catalog.FileVersion{
		FileID:      42,
		Duration:    1440,
		Container:   "mkv",
		VideoTracks: []models.VideoTrack{{Codec: "h264", Width: 1920, Height: 1080}},
		AudioTracks: []models.AudioTrack{
			{Codec: "aac", Language: "ja", Title: "Japanese", Channels: 2, Layout: "stereo", Default: true},
			{Codec: "aac", Language: "en", Title: "English", Channels: 2, Layout: "stereo"},
		},
		SubtitleTracks: []catalog.VersionSubtitleTrack{
			{Language: "en", Codec: "subrip", Title: "Forced", Forced: true, Default: true},
			{Language: "en", Codec: "subrip", Title: "English"},
			{Language: "en", Codec: "subrip", Title: "SDH", HearingImpaired: true},
		},
	}
}

// newTrackMemoryPlay is an episode play that started on Japanese audio and
// the forced English subtitles, the defaults PlaybackInfo resolved.
func newTrackMemoryPlay(t *testing.T, preferenceKey string) (*PlaybackHandler, *recordingTrackPreferences, userstore.UserStore, string) {
	t.Helper()
	codec := NewResourceIDCodec()
	version := trackMemoryVersion()
	source := PlaybackMediaSource{
		ID:                          codec.EncodeIntID(EncodedIDMediaSource, int64(version.FileID)),
		FileID:                      version.FileID,
		Version:                     version,
		SupportsDirectPlay:          true,
		DefaultAudioStreamIndex:     intPtr(trackMemoryJapaneseAudio),
		SelectedAudioStreamIndex:    intPtr(trackMemoryJapaneseAudio),
		DefaultSubtitleStreamIndex:  intPtr(trackMemoryForcedSubtitle),
		SelectedSubtitleStreamIndex: intPtr(trackMemoryForcedSubtitle),
	}
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{
		ID:                       "play-1",
		CompatToken:              "token-1",
		ItemID:                   "episode-1",
		RouteItemID:              codec.EncodeStringID(EncodedIDItem, "episode-1"),
		PreferenceKey:            preferenceKey,
		UpstreamSessionID:        "upstream-1",
		UpstreamPlayMethod:       "direct",
		ProgressPersistenceKnown: true,
		MediaSources:             []PlaybackMediaSource{source},
	})
	userStore := newJellycompatUserStore(t)
	prefs := &recordingTrackPreferences{}
	handler := &PlaybackHandler{
		codec:               codec,
		playbackStore:       store,
		sessionMgr:          &testCompatSessionManager{sessions: map[string]*playback.Session{"upstream-1": {ID: "upstream-1", PlayMethod: playback.PlayDirect, BasePlayMethod: playback.PlayDirect}}},
		tm:                  playback.NewTranscodeManager(),
		storeProvider:       compatTestUserStoreProvider{store: userStore},
		AudioPreferences:    prefs,
		SubtitlePreferences: prefs,
	}
	return handler, prefs, userStore, source.ID
}

func postTrackReport(t *testing.T, handler *PlaybackHandler, path, sourceID string, audio, subtitle int) {
	t.Helper()
	body := fmt.Sprintf(`{"PlaySessionId":"play-1","MediaSourceId":%q,"AudioStreamIndex":%d,"SubtitleStreamIndex":%d,"PositionTicks":600000000}`,
		sourceID, audio, subtitle)
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req = req.WithContext(context.WithValue(req.Context(), compatSessionKey,
		&Session{Token: "token-1", StreamAppUserID: 1, ProfileID: "profile-1"}))
	rec := httptest.NewRecorder()
	switch path {
	case "/Sessions/Playing":
		handler.HandleSessionPlaying(rec, req)
	case "/Sessions/Playing/Stopped":
		handler.HandleSessionPlayingStopped(rec, req)
	default:
		handler.HandleSessionPlayingProgress(rec, req)
	}
	if rec.Code != http.StatusNoContent {
		t.Fatalf("%s: status = %d, body = %s", path, rec.Code, rec.Body.String())
	}
}

// TestPlaybackReportIgnoresTerminalPlays covers a retried or late Stopped
// report for a play whose stop was already handled: the viewer may have
// picked other tracks in a later play since.
func TestPlaybackReportIgnoresTerminalPlays(t *testing.T) {
	handler, prefs, _, sourceID := newTrackMemoryPlay(t, "series-1")
	current, ok := handler.playbackStore.Get("play-1")
	if !ok {
		t.Fatal("play-1 missing")
	}
	current.Terminal = true
	handler.playbackStore.Put(*current)

	postTrackReport(t, handler, "/Sessions/Playing/Stopped", sourceID, trackMemoryEnglishAudio, -1)

	if prefs.attempts != 0 {
		t.Fatalf("write attempts = %d for a terminal play, want 0", prefs.attempts)
	}
}

// TestPlaybackReportSkipsARefusedAudioSwitch covers an audio switch the
// server refused: the play keeps the old track, so the viewer never heard the
// requested one and it is not remembered.
func TestPlaybackReportSkipsARefusedAudioSwitch(t *testing.T) {
	handler, prefs, _, sourceID := newTrackMemoryPlay(t, "series-1")
	if err := handler.playbackStore.Update("play-1", func(s *PlaybackSession) error {
		s.MediaSources[0].HLSRemux = true
		s.MediaSources[0].HLSRemuxAudioStreamIndexes = []int{trackMemoryJapaneseAudio}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	postTrackReport(t, handler, "/Sessions/Playing/Progress", sourceID, trackMemoryEnglishAudio, trackMemoryForcedSubtitle)

	if prefs.attempts != 0 {
		t.Fatalf("saved audio %+v for a refused switch", prefs.audio)
	}
}
