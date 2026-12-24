package catalog

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// A viewer who picked a track titled SDH before Silo read its flag keeps it
// once the flag is known. A choice that may be of a plain track, or that still
// describes an unmarked one, is served as saved.
func TestSavedSDHChoiceSurvivesTheFlag(t *testing.T) {
	t.Parallel()
	track := func(title string, sdh bool) VersionSubtitleTrack {
		return VersionSubtitleTrack{Title: title, Language: "en", Codec: "subrip", HearingImpaired: sdh}
	}
	for _, tc := range []struct {
		name, picked string
		tracks       []VersionSubtitleTrack
		wantSDH      bool
	}{
		{"title says SDH", "English (SDH)", []VersionSubtitleTrack{track("English (SDH)", true), track("English", false)}, true},
		{"only the SDH track has the plain title here", "English", []VersionSubtitleTrack{track("English", true), track("SUBRIP", false)}, false},
		{"another copy is unmarked", "English (SDH)", []VersionSubtitleTrack{track("English (SDH)", true), track("English (SDH)", false)}, false},
	} {
		saved := &userstore.SubtitleTrackSignature{Source: "embedded", Language: "eng", Codec: "subrip", Label: tc.picked}
		detail := &WatchDetail{Versions: []FileVersion{{SubtitleTracks: tc.tracks}}}
		subtitleDefaults{TrackSignature: saved}.applyToWatchDetail(detail)
		if got := detail.EffectiveSubtitleTrackSignature.HearingImpaired; got != tc.wantSDH {
			t.Errorf("%s: served hearing_impaired = %t, want %t", tc.name, got, tc.wantSDH)
		}
		if saved.HearingImpaired {
			t.Errorf("%s: the stored choice was changed", tc.name)
		}
	}
}
