package hls

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// Only messages of known shapes reach the log; everything else, whatever it
// quotes, is counted and dropped.
func TestOnlyFFmpegMessagesOfKnownShapesAreLogged(t *testing.T) {
	kept := []string{
		"[h264 @ 0x56f9d52abbc0] non-existing PPS 0 referenced",
		"[h264 @ 0x56f9d52abbc0] decode_slice_header error",
		"[mpeg2video @ 0x5b380ad854c0] ac-tex damaged at 46 40",
		"Last message repeated 1 times",
		"[mpegts @ 0x55d] Packet corrupt (stream = 0, dts = 123456).",
		"Conversion failed!",
		"Error during demuxing: Invalid data found when processing input",
		"Timestamps are unset in a packet for stream 0. This is deprecated and will stop working in the future. Fix your code to set the timestamps properly",
	}
	leaks := []string{
		"[mpegts @ 0x55d] Error opening http://user:pw@provider.example:8080/live/abc/123.ts",
		"service_name 'Secret Channel' provider 'Someone'",
		"connect to 198.51.100.7:554 failed",
		"peer 2001::1 reset",
		"peer ::1 reset",
		"peer [::1]:8080 reset",
		"mapped ::ffff:192.0.2.1",
		"redirected to //cdn.provider.example/live/123",
		"source src_cdn.provider.example",
		"title 'SecretProviderToken123",
		"[h264 @ 0x56f9d52abbc0] non-existing PPS 0 referenced provider.example",
		"Error during demuxing: Secret Channel Name",
		"Timestamps are unset in a packet for stream 0. Secret Channel Name",
	}
	var out bytes.Buffer
	log := newStderrLog(slog.New(slog.NewTextHandler(&out, nil)))
	for _, line := range append(append([]string{}, kept...), leaks...) {
		_, _ = log.Write([]byte(line + "\n"))
	}
	_, _ = log.Write([]byte(strings.Repeat("x", 2*maxPartial) + "No space left on device\n"))
	log.close()
	logged := out.String() + log.lastLines()
	for _, secret := range []string{"provider", "Secret", "Someone", "198.51", "2001", "::", "cdn", "Token", "user:pw"} {
		if strings.Contains(logged, secret) {
			t.Fatalf("%q reached the log:\n%s", secret, logged)
		}
	}
	for _, line := range kept {
		if !strings.Contains(out.String(), line) {
			t.Fatalf("%q was not logged:\n%s", line, out.String())
		}
	}
	if !strings.Contains(out.String(), "unrecognized=13") {
		t.Fatalf("the dropped lines were not counted:\n%s", out.String())
	}
	if !log.diskFull() {
		t.Fatal("a full disk in a long line was not seen")
	}
}
