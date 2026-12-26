package livetv

import "testing"

// A reason is counted apart by its value only for the stream facts a
// stream can leave unstated, and for an H.265 copy not given because of HDR;
// every copy failure counts as one reason.
func TestReasonKeySplitsOnlyTheStreamFacts(t *testing.T) {
	for r, want := range map[PlanReason]string{
		{Code: ReasonCopyUnsafe, Value: Unknown}:           "copy_unsafe",
		{Code: ReasonCopyUnsafe, Value: CopyUnsafeOpenGOP}: "copy_unsafe",
		{Code: ReasonBitDepth, Value: Unknown}:             "bit_depth=unknown",
		{Code: ReasonBitDepth, Value: "10"}:                "bit_depth",
		{Code: ReasonChroma, Value: Unknown}:               "chroma=unknown",
		{Code: ReasonAudioProfile, Value: Unknown}:         "audio_profile=unknown",
		{Code: ReasonAudioProfile, Value: AudioMayBeHE}:    "audio_profile=may_be_he",
		{Code: ReasonAudioProfile, Value: "main"}:          "audio_profile",
		{Code: ReasonAudioChannels, Value: Unknown}:        "audio_channels=unknown",
		{Code: ReasonAudioChannels, Value: "6"}:            "audio_channels",
		{Code: ReasonAudioCodec, Value: Unknown}:           "audio_codec",
		{Code: ReasonNotGivenHEVC, Value: NotHDR}:          "hevc_not_given=not_hdr",
		{Code: ReasonNotGivenHEVC, Value: NotDeclared}:     "hevc_not_given",
	} {
		if got := ReasonKey(r); got != want {
			t.Errorf("%s=%s keyed %q, want %q", r.Code, r.Value, got, want)
		}
	}
}
