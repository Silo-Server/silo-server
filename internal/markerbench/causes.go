package markerbench

import (
	"strings"

	"github.com/Silo-Server/silo-server/internal/intromarkers"
)

// A cause names why a case failed from the evidence detection had, so that the
// failure table ranks what to work on and not only what went wrong. Its parts
// run from the symptom to the detail.

// harmCause explains a harmful marker.
func harmCause(c *Case) string {
	if c.Row.Kind == KindIntro {
		return introHarmCause(c)
	}
	return creditsHarmCause(c)
}

func introHarmCause(c *Case) string {
	symptom := introSymptom(c)
	// Nothing about the comparison matters when the intro was not in the
	// audio it read.
	if c.Label.Truth != nil && !sampled(c) {
		return join(symptom, "intro outside the sample")
	}
	where := "starts later"
	if c.Marker.Start == 0 {
		where = "starts at 0:00"
	}
	return join(symptom, where, introAgreement(c.Marker), silenceEvidence(c), partnerEvidence(c))
}

func introSymptom(c *Case) string {
	switch {
	case c.False:
		return "false intro"
	case c.Wrong:
		return "wrong place"
	case c.Early && c.Over:
		return "starts early and ends late"
	case c.Early:
		return "starts early"
	}
	return "ends late"
}

// introAgreement reads the confidence tiers of docs/architecture/intro-detection.md.
func introAgreement(m *Marker) string {
	switch {
	case m.Algorithm == intromarkers.ChromaprintAnchorAlgorithm:
		return "from an anchor"
	case !strings.HasPrefix(m.Algorithm, "chromaprint:"):
		return "from a chapter"
	case m.Confidence >= 0.9:
		return "season agrees"
	case m.Confidence >= 0.65:
		return "season disagrees"
	}
	return "short match"
}

func silenceEvidence(c *Case) string {
	if c.Row.Silences {
		return "silences recorded"
	}
	return "no silences recorded"
}

func partnerEvidence(c *Case) string {
	switch {
	case c.Row.Partners == 0:
		return "no partners"
	case c.Row.Partners == 1:
		return "1 partner"
	case c.Row.Partners <= 7:
		return "2-7 partners"
	}
	return "8+ partners"
}

func creditsHarmCause(c *Case) string {
	var symptom string
	switch {
	case c.Wrong && c.Marker.End <= c.Label.Truth[0]:
		symptom = "wrong place, before the credits"
	case c.Wrong:
		symptom = "wrong place, after the credits"
	case c.Early && c.Over:
		symptom = "starts early and ends late"
	case c.Early:
		symptom = "starts early"
	default:
		symptom = "ends late"
	}
	if c.EarlyAssumed {
		symptom += " (screen not checked)"
	}
	return join(symptom, "start from "+c.Row.StartFrom, keyframeEvidence(c), sceneEvidence(c))
}

func keyframeEvidence(c *Case) string {
	switch {
	case c.Row.Keyframes == 0:
		return "no keyframes"
	case c.Row.TextRuns == 0:
		return "no credits run in the keyframes"
	}
	return "credits run seen"
}

func sceneEvidence(c *Case) string {
	if c.Label.Bounded {
		return "a scene follows"
	}
	return "nothing follows"
}

// missCause explains a file with truth and no marker. The first missing
// requirement names it.
func missCause(c *Case) string {
	switch {
	case c.Row.HeldOut:
		return "held out: another source marked the file"
	case c.Row.Kind == KindIntro:
		return introMissCause(c)
	}
	return creditsMissCause(c)
}

func introMissCause(c *Case) string {
	cfg := intromarkers.DefaultConfig("")
	length := c.Label.Truth[1] - c.Label.Truth[0]
	switch {
	case !c.Row.Fingerprint:
		return "no usable fingerprint"
	case c.Row.Partners == 0:
		return "no other episode to compare"
	case !sampled(c):
		return "intro outside the sample"
	case length < float64(cfg.MinimumIntroDurationSeconds), length > float64(cfg.MaximumIntroDurationSeconds):
		return "intro length outside the detector's bounds"
	}
	size := "20 s or longer"
	if length < 20 {
		size = "under 20 s"
	}
	return join("nothing confirmed", "intro "+size, silenceEvidence(c), partnerEvidence(c))
}

func creditsMissCause(c *Case) string {
	episode := c.Row.Kind == KindCredits
	switch {
	case !sampled(c):
		return "credits start before the sample"
	case c.Row.Keyframes == 0 && !c.Row.Fingerprint:
		return "no usable evidence"
	case !episode:
		return join("nothing accepted", keyframeEvidence(c))
	}
	audio := "no audio match"
	switch {
	case c.Row.Audio != "":
		audio = c.Row.Audio + " audio match"
	case !c.Row.Fingerprint:
		audio = "no fingerprint"
	case c.Row.Partners == 0:
		audio = "no other episode to compare"
	}
	return join("nothing accepted", audio, keyframeEvidence(c))
}

// sampled reports whether the media detection read covers the truth. For
// credits only the start counts: the sample runs to the end of the file.
func sampled(c *Case) bool {
	if c.Label.Truth[0] < c.Row.Sample[0]-timeTolerance {
		return false
	}
	return c.Row.Kind != KindIntro || c.Label.Truth[1] <= c.Row.Sample[1]+timeTolerance
}

// join writes the parts of a cause.
func join(parts ...string) string { return strings.Join(parts, " | ") }
