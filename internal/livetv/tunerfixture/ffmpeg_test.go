package tunerfixture_test

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/ingest"
	"github.com/Silo-Server/silo-server/internal/livetv/tunerfixture"
)

// ffmpegSource is the fixture's FFmpeg source, or a skip when the machine
// has no FFmpeg.
func ffmpegSource(t *testing.T) tunerfixture.Source {
	t.Helper()
	path, drawtext, err := tunerfixture.CheckFFmpeg(context.Background(), "ffmpeg")
	if errors.Is(err, tunerfixture.ErrNoFFmpeg) {
		t.Skip("ffmpeg not installed")
	}
	if err != nil {
		t.Fatal(err)
	}
	return tunerfixture.FFmpeg{Path: path, Text: drawtext, Log: slog.New(slog.DiscardHandler)}.Source()
}

// readSome reads n bytes of a stream, failing the test past a deadline.
func readSome(t *testing.T, s livetv.Stream, n int) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		// A stream reads whole packets: a buffer of many.
		buf := make([]byte, 64<<10)
		for read := 0; read < n; {
			m, err := s.Read(buf)
			if err != nil {
				done <- err
				return
			}
			read += m
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("reading the stream: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the stream sent too little")
	}
}

// The HEVC channels are what the server's probe and lineup take for HEVC in
// SDR and in HDR10.
func TestAdaptersPlayTheFixturesHEVC(t *testing.T) {
	source := ffmpegSource(t)
	_, srv := start(t, tunerfixture.Config{Channels: 2, Tuners: 2, Source: source,
		Profiles: []tunerfixture.Profile{tunerfixture.ProfileHEVC, tunerfixture.ProfileHEVCHDR}})
	tuner := ingest.NewTuner()
	lineup, err := tuner.Lineup(t.Context(), ref, tunerConfig(srv))
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []livetv.StreamInfo{
		{VideoCodec: "hevc", AudioCodec: "aac", BitDepth: 8, Height: 720},
		{VideoCodec: "hevc", AudioCodec: "eac3", BitDepth: 10, Height: 720, DynamicRange: livetv.DynamicRangeHDR10},
	} {
		channel := lineup.Channels[i]
		if channel.VideoCodec != want.VideoCodec || channel.AudioCodec != want.AudioCodec || channel.Unsupported != "" {
			t.Errorf("lineup: %+v", channel)
		}
		stream, err := tuner.Open(t.Context(), ref, tunerConfig(srv), channel.Locator)
		if err != nil {
			t.Fatalf("channel %d: %v", i+1, err)
		}
		info := stream.Info()
		_ = stream.Close()
		got := livetv.StreamInfo{VideoCodec: info.VideoCodec, AudioCodec: info.AudioCodec, BitDepth: info.BitDepth, Height: info.Height, DynamicRange: info.DynamicRange}
		if got != want {
			t.Errorf("channel %d: %+v, want %+v", i+1, got, want)
		}
	}
}

// TestAdaptersPlayTheFixture drives the server's real tuner and playlist
// adapters against the fixture with FFmpeg making the streams: the lineup,
// a tune of each profile with what the server's probe makes of it, the
// tuner limit, and a stream the fixture drops, which the adapter reports as
// a source that went away.
func TestAdaptersPlayTheFixture(t *testing.T) {
	source := ffmpegSource(t)
	fx, srv := start(t, tunerfixture.Config{Channels: 4, Tuners: 2, Source: source})
	ctx := context.Background()
	tuner := ingest.NewTuner()
	lineup, err := tuner.Lineup(ctx, ref, tunerConfig(srv))
	if err != nil || len(lineup.Channels) != 4 {
		t.Fatalf("lineup: %d channels, %v", len(lineup.Channels), err)
	}

	progressive, err := tuner.Open(ctx, ref, tunerConfig(srv), lineup.Channels[0].Locator)
	if err != nil {
		t.Fatalf("tuning the H.264 channel: %v", err)
	}
	defer func() { _ = progressive.Close() }()
	if info := progressive.Info(); info.VideoCodec != "h264" || info.AudioCodec != "aac" || info.Interlaced || info.Height != 720 {
		t.Errorf("H.264 channel: %+v", info)
	}
	interlaced, err := tuner.Open(ctx, ref, tunerConfig(srv), lineup.Channels[1].Locator)
	if err != nil {
		t.Fatalf("tuning the MPEG-2 channel: %v", err)
	}
	if info := interlaced.Info(); info.VideoCodec != "mpeg2video" || info.AudioCodec != "ac3" || !info.Interlaced || info.Height != 1080 {
		t.Errorf("MPEG-2 channel: %+v", info)
	}
	readSome(t, progressive, 256<<10)
	readSome(t, interlaced, 256<<10)

	// Both tuners are in use.
	var limit *livetv.LimitError
	if _, err := tuner.Open(ctx, ref, tunerConfig(srv), lineup.Channels[2].Locator); !errors.As(err, &limit) {
		t.Fatalf("a third tune: %v, want the source's limit", err)
	}
	_ = interlaced.Close()
	waitFor(t, fx, "a tuner freed", func(s tunerfixture.State) bool { return s.TunersInUse == 1 })

	// Channel 3 is cut once it plays, however long the open took.
	dropped, err := tuner.Open(ctx, ref, tunerConfig(srv), lineup.Channels[2].Locator)
	if err != nil {
		t.Fatalf("tuning the channel that drops: %v", err)
	}
	defer func() { _ = dropped.Close() }()
	readSome(t, dropped, 64<<10)
	if n := fx.Drop(3); n != 1 {
		t.Fatalf("dropping channel 3 cut %d readers", n)
	}
	ended := make(chan error, 1)
	go func() {
		buf := make([]byte, 64<<10)
		for {
			if _, err := dropped.Read(buf); err != nil {
				ended <- err
				return
			}
		}
	}()
	select {
	case err := <-ended:
		if !errors.Is(err, livetv.ErrUpstreamUnavailable) {
			t.Errorf("the dropped stream ended with %v, want the source gone", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the stream was not dropped")
	}

	// The playlist's address of channel 1 joins the encoder the tuner
	// stream runs, and takes no tuner.
	playlist := ingest.NewPlaylist("")
	channels, err := playlist.Lineup(ctx, ref, playlistConfig(srv))
	if err != nil {
		t.Fatal(err)
	}
	shared, err := playlist.Open(ctx, ref, playlistConfig(srv), channels.Channels[0].Locator)
	if err != nil {
		t.Fatalf("opening a playlist channel: %v", err)
	}
	defer func() { _ = shared.Close() }()
	readSome(t, shared, 64<<10)
	if st := fx.State(); st.TunersInUse != 1 || !contains(st.Encoders, 1) {
		t.Errorf("state with a tuner and a playlist reader of one channel: %+v", st)
	}
}
