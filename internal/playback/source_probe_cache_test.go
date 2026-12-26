package playback

import (
	"context"
	"log"
	"log/slog"
	"testing"
	"time"
)

// blockingLog holds a record with the given message until release is closed,
// and drops the others.
type blockingLog struct {
	slog.Handler
	message string
	reached chan struct{}
	release chan struct{}
}

func (h *blockingLog) Enabled(context.Context, slog.Level) bool { return true }

func (h *blockingLog) Handle(_ context.Context, record slog.Record) error {
	if record.Message == h.message {
		close(h.reached)
		<-h.release
	}
	return nil
}

// Playback starts that wait for the same probe must get its answer even while
// the log blocks, or they run out of time and assume the file is fine.
func TestProbeAnswersWaitingCallersWhileTheLogBlocks(t *testing.T) {
	for _, test := range []struct {
		name, message, body string
		ask                 func(ctx context.Context, ffmpeg, file string) bool
		want                bool
	}{
		{
			name: "dolby vision strip", message: "dolby vision rpu strip probed", body: "echo 'Error applying bitstream filters to a packet' >&2\n",
			ask: NewDVRPUProbe().CanStrip,
		},
		{
			name: "audio decoder", message: "audio decode probed", want: true,
			ask: func(ctx context.Context, ffmpeg, file string) bool {
				return AudioTrackDecodes(ctx, ffmpeg, file, 0, 3600, 0)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ffmpeg, calls := standInFFmpeg(t, test.body)
			file := writeProbeFile(t, "source")
			handler := &blockingLog{Handler: slog.DiscardHandler, message: test.message, reached: make(chan struct{}), release: make(chan struct{})}
			logger, writer, flags := slog.Default(), log.Writer(), log.Flags()
			slog.SetDefault(slog.New(handler))
			first := make(chan bool, 1)
			t.Cleanup(func() {
				close(handler.release)
				<-first
				slog.SetDefault(logger)
				log.SetOutput(writer)
				log.SetFlags(flags)
			})
			go func() { first <- test.ask(t.Context(), ffmpeg, file) }()
			select {
			case <-handler.reached:
			case <-time.After(20 * time.Second):
				t.Fatal("the probe was not logged")
			}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			got := test.ask(ctx, ffmpeg, file)

			if ctx.Err() != nil {
				t.Error("the second caller waited for the log")
			}
			if got != test.want {
				t.Errorf("the second caller got %v, want %v", got, test.want)
			}
			if runs := len(calls()); runs != 1 {
				t.Errorf("FFmpeg ran %d times, want 1", runs)
			}
		})
	}
}
