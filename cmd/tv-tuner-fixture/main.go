// Command tv-tuner-fixture stands in for a network tuner and for a playlist
// source with its guide file, serving synthetic channels made on demand with
// FFmpeg, for development and tests of the live channels. README.md has the
// flags and how to add it to a development server.
package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv/tunerfixture"
)

// faultFlags is the repeatable -fault flag.
type faultFlags map[int]tunerfixture.Fault

func (f faultFlags) String() string { return "" }

func (f faultFlags) Set(arg string) error {
	n, fault, err := tunerfixture.ParseChannelFault(arg)
	if err != nil {
		return err
	}
	f[n] = fault
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "tv-tuner-fixture:", err)
		os.Exit(1)
	}
}

func run() error {
	faults := faultFlags{}
	listen := flag.String("listen", "", "address to serve on, required: an interface the server reaches, such as 192.168.1.50:5004 "+
		"or a container network address; not loopback, which the server refuses")
	channels := flag.Int("channels", 8, "how many channels to list")
	tuners := flag.Int("tuners", tunerfixture.DefaultTuners, "how many tuner streams may run at once, 1 to 255; the device reports it and the server takes it as the source's stream limit")
	playlistEncoders := flag.Int("playlist-encoders", tunerfixture.DefaultPlaylistEncoders,
		"how many channels playlist readers may keep running at once; a playlist stream of one more channel is answered 503")
	profiles := flag.String("profiles", "h264,mpeg2", "stream profiles given to the channels in turn: h264, mpeg2, file, h264i, h264ac3, opengop, aac24k, hevc, hevchdr, loopclip (a short clip sent again and again), loopclipflagged (the same, each seam flagged with no clock), loopcliplong (a ten-second clip sent again and again)")
	loopFile := flag.String("loop-file", "", "transport stream file the file profile loops")
	ffmpeg := flag.String("ffmpeg", "ffmpeg", "FFmpeg binary")
	deviceID := flag.String("device-id", "1F1C0001", "tuner device id, eight hexadecimal digits")
	drm := flag.Int("drm", 1, "copy-protected channels added to the end of the tuner lineup")
	account := flag.String("account", "fixture-account", "account name in the playlist's stream addresses")
	password := flag.String("password", "fixture-secret", "password in the playlist's stream addresses")
	guideHours := flag.Int("guide-hours", 12, "hours of guide ahead of now")
	largeChannels := flag.Int("large-channels", 0, "also serve a large synthetic playlist of this many channels at /large/playlist, and its guide at /large/guide; 0 serves none")
	largeGuide := flag.Int("large-guide-channels", 5000, "stations in the large guide file")
	largePrograms := flag.Int("large-programs", 200000, "programs in the large guide file, about")
	largeChanged := flag.Int("large-changed", 0, "tenths of the large playlist renamed, as a later read of the same source")
	largeGone := flag.Int("large-gone", 0, "tenths of the large playlist left out, as a later read of the same source")
	discovery := flag.Bool("discovery", false, "answer tuner discovery on UDP port 65001 (the server then reads the device on port 80)")
	flag.Var(faults, "fault", "a channel's fault, <channel>=<kind:value>[,...] with kinds slow, status, drop, stall; repeatable")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if *listen == "" {
		// No default: the control routes under /fixture/ answer anyone
		// who reaches the listener, so where it listens is chosen.
		return errors.New("-listen is required: name the interface to serve on, such as 192.168.1.50:5004, " +
			"or 0.0.0.0:5004 inside an isolated container network")
	}
	if *tuners < 1 || *tuners > 255 {
		return fmt.Errorf("-tuners %d: a device has 1 to 255", *tuners)
	}
	if *playlistEncoders < 1 {
		return fmt.Errorf("-playlist-encoders %d: at least 1", *playlistEncoders)
	}
	if raw, err := hex.DecodeString(*deviceID); err != nil || len(raw) != 4 {
		return fmt.Errorf("-device-id %q: want eight hexadecimal digits", *deviceID)
	}
	var list []tunerfixture.Profile
	for name := range strings.SplitSeq(*profiles, ",") {
		p, err := tunerfixture.ParseProfile(strings.TrimSpace(name))
		if err != nil {
			return err
		}
		if p == tunerfixture.ProfileFile && *loopFile == "" {
			return errors.New("the file profile needs -loop-file")
		}
		list = append(list, p)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	path, drawtext, err := tunerfixture.CheckFFmpeg(ctx, *ffmpeg)
	if err != nil {
		return err
	}
	if !drawtext {
		log.WarnContext(ctx, "this FFmpeg has no drawtext filter: the channels carry no number or clock")
	}
	source := tunerfixture.FFmpeg{Path: path, LoopFile: *loopFile, Text: drawtext, Log: log}
	fixture, err := tunerfixture.New(tunerfixture.Config{
		Channels: *channels, Tuners: *tuners, MaxPlaylistEncoders: *playlistEncoders, Profiles: list, DeviceID: strings.ToUpper(*deviceID), DRMChannels: *drm,
		Account: *account, Password: *password, GuideHours: *guideHours, Faults: faults, Source: source.Source(), Log: log,
		Large: tunerfixture.Large{Channels: *largeChannels, GuideChannels: *largeGuide, Programs: *largePrograms, Changed: *largeChanged, Gone: *largeGone},
	})
	if err != nil {
		return err
	}
	defer fixture.Close()

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", *listen)
	if err != nil {
		return err
	}
	if addr, ok := ln.Addr().(*net.TCPAddr); ok && addr.IP.IsLoopback() {
		log.WarnContext(ctx, "listening on loopback: the server refuses loopback addresses, so it cannot reach this fixture")
	}
	if *discovery {
		conn, err := lc.ListenPacket(ctx, "udp4", fmt.Sprintf(":%d", tunerfixture.DiscoveryPort))
		if err != nil {
			return fmt.Errorf("discovery: %w", err)
		}
		go func() {
			if err := tunerfixture.ServeDiscovery(ctx, conn, strings.ToUpper(*deviceID), *tuners, log); err != nil {
				log.ErrorContext(ctx, "discovery stopped", "err", err)
			}
		}()
	}
	log.InfoContext(ctx, "serving", "listen", ln.Addr().String(), "channels", *channels, "tuners", *tuners, "profiles", *profiles,
		"tuner", "/discover.json", "playlist", "/playlist", "guide", "/guide", "ffmpeg", path)
	return serve(ctx, log, ln, fixture)
}

// serve serves the fixture on ln until ctx ends, then stops taking
// connections, ends every request, and returns once every encoder has been
// closed and its FFmpeg has exited.
func serve(ctx context.Context, log *slog.Logger, ln net.Listener, fixture *tunerfixture.Server) error {
	// Every request's context ends with the signal, so a stalled or slow
	// stream returns at once and Shutdown does not wait on it.
	server := &http.Server{Handler: fixture.Handler(), ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		// ctx has ended; the drain gets five seconds of its own.
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			log.WarnContext(shutdown, "connections still open at shutdown", "err", err)
		}
		// Then every encoder, waiting for each FFmpeg to end.
		fixture.Close()
	}()
	if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	// Serve returns as soon as the listener closes; the handlers and the
	// encoders are waited for here.
	<-stopped
	log.InfoContext(context.WithoutCancel(ctx), "stopped")
	return nil
}
