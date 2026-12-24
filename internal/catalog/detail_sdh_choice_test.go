package catalog

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// A viewer who picked the SDH track before Silo read its flag keeps it once
// the flag is known. A choice that still describes a plain track stays plain.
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
		{"SDH track by title", "English SDH", []VersionSubtitleTrack{track("English SDH", true), track("English", false)}, true},
		{"plain track beside it", "English", []VersionSubtitleTrack{track("English SDH", true), track("English", false)}, false},
		{"both share a label", "SUBRIP", []VersionSubtitleTrack{track("SUBRIP", true), track("SUBRIP", false)}, false},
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
