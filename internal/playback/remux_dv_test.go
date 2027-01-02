package playback

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeRemuxFFmpeg stands in for an ffmpeg that carries the dovi_rpu and
// filter_units filters and records the arguments of every non-probe
// invocation. When probeFails is set it cannot parse this source's RPU: it
// fails the probe the way the real one does (rejecting packets while exiting
// 0); otherwise the probe succeeds.
func writeRemuxFFmpeg(t *testing.T, probeFails bool) (bin, argLog string) {
	t.Helper()
	dir := t.TempDir()
	bin = filepath.Join(dir, "ffmpeg")
	argLog = filepath.Join(dir, "args")
	probe := "  *'-f null'*) exit 0;;\n"
	if probeFails {
		probe = "  *'-f null'*) echo '[dovi_rpu @ 0x55] Failed to read unit 1 (type 39).' >&2; exit 0;;\n"
	}
	script := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  *-bsfs*) printf 'dovi_rpu\\nfilter_units\\n'; exit 0;;\n" +
		probe +
		"esac\n" +
		"echo \"$*\" >> " + argLog + "\n" +
		"exit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}
	return bin, argLog
}

func recordedRemuxArgs(t *testing.T, session *RemuxSession, argLog string) string {
	t.Helper()
	_, _ = io.ReadAll(session)
	_ = session.Close()
	recorded, err := os.ReadFile(argLog)
	if err != nil {
		t.Fatalf("the remux never ran: %v", err)
	}
	return string(recorded)
}

// The preserve mode, not the caller, decides the sample-entry tagging:
// the argument builder cannot be handed the flag directly by production code, so the
// mapping from RemuxDVPreserveV3 must be exercised through the mode switch.
func TestPreserveModeTagsTheSampleEntry(t *testing.T) {
	for _, profile := range []int{5, 8} {
		bin, argLog := writeRemuxFFmpeg(t, false)
		session, err := StartRemuxWithDVMode(t.Context(), remuxSourceFile(t), "mp4", 0, false, -1, profile, RemuxDVPreserveV3, bin)
		if err != nil {
			t.Fatalf("preserve remux refused profile %d: %v", profile, err)
		}
		recorded := recordedRemuxArgs(t, session, argLog)
		if !strings.Contains(recorded, "-tag:v dvh1") || !strings.Contains(recorded, "-strict unofficial") {
			t.Fatalf("preserve mode must map to dvh1 + -strict unofficial for profile %d: %s", profile, recorded)
		}
	}
}

func remuxSourceFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(path, []byte("not really a movie"), 0o600); err != nil {
		t.Fatalf("write remux fixture: %v", err)
	}
	return path
}

// The legacy/auto mode derives the strip from the profile alone, with no plan
// to consult — the web player, jellycompat and pre-v3 stream tokens all arrive
// here. An unparseable RPU has to neutralize the profile the same way a missing
// dovi_rpu filter does, or the filter rejects every packet and the response
// never produces a byte.
func TestLegacyRemuxDropsTheStripForAnUnstrippableSource(t *testing.T) {
	bin, argLog := writeRemuxFFmpeg(t, true)
	path := remuxSourceFile(t)

	session, err := StartRemuxWithDVMode(context.Background(), path, "mp4", 0, false, -1, 7, RemuxDVLegacyAutoV3, bin)
	if err != nil {
		t.Fatalf("legacy remux refused to start: %v", err)
	}
	// Drain to EOF so the stand-in has finished recording before it is killed.
	if recorded := recordedRemuxArgs(t, session, argLog); strings.Contains(recorded, DV7ToHDR10BitstreamFilter) {
		t.Fatalf("the hanging filter survived into the remux: %s", recorded)
	}
}

// The explicit v3 recipe has already promised the client HDR10. Reaching it
// with an unstrippable source means a session or stream token minted before
// the verdict was known, and neither honouring nor silently dropping the strip
// is right: fail so the request gets a definite error instead of a stalled
// stream, and so the next start re-plans onto a route that works.
func TestExplicitStripRecipeRefusesAnUnstrippableSource(t *testing.T) {
	bin, _ := writeRemuxFFmpeg(t, true)
	path := remuxSourceFile(t)

	session, err := StartRemuxWithDVMode(context.Background(), path, "mp4", 0, false, -1, 7, RemuxDVStripToHDR10V3, bin)
	if err == nil {
		session.Close()
		t.Fatal("the explicit HDR10 strip accepted a source it cannot strip")
	}
	if !strings.Contains(err.Error(), "cannot be stripped") {
		t.Fatalf("error = %v, want it to name the unstrippable source", err)
	}
}

func TestRemuxFastStartFlagsAndContainerProbeBudget(t *testing.T) {
	videoArgs := strings.Join(buildRemuxArgsWithContainer("/media/movie.mkv", "mkv", "mp4", 0, false, 0, 0, false, false, 2, 2, 192, false, "aac", nil), " ")
	for _, want := range []string{"-analyzeduration 500000 -probesize 500000 -fpsprobesize 0", "-frag_duration 150000", "-flush_packets 1"} {
		if !strings.Contains(videoArgs, want) {
			t.Fatalf("video remux args missing %q:\n%s", want, videoArgs)
		}
	}

	audioArgs := strings.Join(buildRemuxArgsWithContainer("/media/book.m4b", "mp4", "mp4", 0, false, 0, 0, false, true, 2, 2, 192, false, "aac", nil), " ")
	if !strings.Contains(audioArgs, "-frag_duration 2000000") || !strings.Contains(audioArgs, "-flush_packets 1") {
		t.Fatalf("audio-only remux args should keep 2000000 frag_duration with flush_packets:\n%s", audioArgs)
	}

	relayedMKV := strings.Join(buildRemuxArgsWithContainer("http://127.0.0.1:9999/source/1", "mkv", "mp4", 0, false, 0, 0, false, false, 2, 2, 192, false, "aac", nil), " ")
	if !strings.Contains(relayedMKV, "-analyzeduration 500000 -probesize 500000 -fpsprobesize 0") {
		t.Fatalf("relayed MKV with known container should use tight probe budget:\n%s", relayedMKV)
	}

	localTS := strings.Join(buildRemuxArgsWithContainer("/media/capture.ts", "", "mp4", 0, false, 0, 0, false, false, 2, 2, 192, false, "aac", nil), " ")
	if !strings.Contains(localTS, "-analyzeduration 3000000 -probesize 5000000") || strings.Contains(localTS, "-fpsprobesize 0") {
		t.Fatalf("local MPEG-TS should keep wide probe budget without fpsprobesize 0:\n%s", localTS)
	}
}
