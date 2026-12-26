package hls

import (
	"context"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// ResolveEncoder uses the executing process's device pool for both integrated
// and remote live video. A slow hardware probe must not stall a channel start.
func ResolveEncoder(ctx context.Context, accel, device, ffmpeg string) (Encoder, func()) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	backend := playback.ResolveHWAccelWithFFmpegContext(ctx, accel, ffmpeg, device)
	if backend == "" {
		backend = playback.HWAccelNone
	}
	selected, release := playback.AcquireHWDevice(device, backend)
	return Encoder{Backend: backend, Device: selected}, release
}

// ResolveToneMap is the filter FFmpeg brings HDR live video down to SDR with,
// as library playback found it to work in software: a live conversion decodes
// and filters on the CPU. It is "" for a build of FFmpeg that has none.
func ResolveToneMap(ctx context.Context, dynamicRange, ffmpeg string) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	found, err := tonemap.Probe(ctx, ffmpeg, "", "")
	if err != nil {
		return ""
	}
	return found.FilterFor(tonemap.ModeSoftware, toneMapSource(dynamicRange))
}

func toneMapSource(dynamicRange string) tonemap.SourceKind {
	if dynamicRange == livetv.DynamicRangeHLG {
		return tonemap.SourceHLG
	}
	return tonemap.SourcePQ
}
