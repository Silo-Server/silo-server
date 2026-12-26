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
	track := func(title string, sdh, forced bool) VersionSubtitleTrack {
		return VersionSubtitleTrack{Title: title, Language: "en", Codec: "subrip", HearingImpaired: sdh, Forced: forced}
	}
	file := func(tracks ...VersionSubtitleTrack) FileVersion { return FileVersion{SubtitleTracks: tracks} }
	const sdhTitle = "English (SDH)"
	for _, tc := range []struct {
		name, picked string
		versions     []FileVersion
		wantSDH      bool
	}{
		{"title says SDH", sdhTitle, []FileVersion{file(track(sdhTitle, true, false), track("English", false, false))}, true},
		{"only the SDH track has the plain title here", "English", []FileVersion{file(track("English", true, false), track("SUBRIP", false, false))}, false},
		{"another copy is unmarked", sdhTitle, []FileVersion{file(track(sdhTitle, true, false)), file(track(sdhTitle, false, false))}, false},
		{"only a forced track has the title", sdhTitle, []FileVersion{file(track(sdhTitle, true, true))}, false},
	} {
		saved := &userstore.SubtitleTrackSignature{Source: "embedded", Language: "eng", Codec: "subrip", Label: tc.picked}
		watch, item := &WatchDetail{Versions: tc.versions}, &ItemDetail{Versions: tc.versions}
		subtitleDefaults{TrackSignature: saved}.applyToWatchDetail(watch)
		subtitleDefaults{TrackSignature: saved}.applyToItemDetail(item)
		if got := watch.EffectiveSubtitleTrackSignature.HearingImpaired; got != tc.wantSDH {
			t.Errorf("%s: watch detail hearing_impaired = %t, want %t", tc.name, got, tc.wantSDH)
		}
		if got := item.EffectiveSubtitleTrackSignature.HearingImpaired; got != tc.wantSDH {
			t.Errorf("%s: item detail hearing_impaired = %t, want %t", tc.name, got, tc.wantSDH)
		}
		if saved.HearingImpaired {
			t.Errorf("%s: the stored choice was changed", tc.name)
		}
	}
}
