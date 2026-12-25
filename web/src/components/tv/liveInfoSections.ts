import type { LiveStalls } from "@/api/v2/tvLive";
import { numberText, type Translate } from "@/i18n";
import { formatBitrate, formatChannels, formatSampleRate } from "@/lib/mediaFormat";
import { formatDecimal } from "@/lib/numberFormat";
import type { PlaybackInfoSection } from "@/player/playback-info";

import { codecName, liveMethodText, liveReasonText, type LivePlayback } from "./livePlaybackText";

/** What the page measures of the player itself, once a second. */
export interface LiveRuntimeStats {
  playerWidth?: number;
  playerHeight?: number;
  videoWidth?: number;
  videoHeight?: number;
  droppedFrames?: number | null;
  /** Seconds buffered past the playhead. */
  bufferAhead?: number;
  /** Seconds behind the live edge. */
  behindLive?: number;
}

const DASH = "—";

function seconds(t: Translate, value: number | undefined): string {
  if (value === undefined || !Number.isFinite(value)) return DASH;
  return t("web.tv.live.info.seconds", { seconds: formatDecimal(Math.max(0, value), 1) });
}

function size(width?: number, height?: number): string {
  return width && height ? `${width}×${height}` : DASH;
}

function videoCodec(
  codec: string | undefined,
  profile: string | undefined,
  level: number | undefined,
): string {
  const parts = [codecName(codec)];
  if (profile) parts.push(profile.charAt(0).toUpperCase() + profile.slice(1));
  if (level) parts.push(formatDecimal(level / 10, 1));
  return parts.filter(Boolean).join(" ") || DASH;
}

/**
 * The live player's playback information, in the sections and row style of
 * the on-demand player's (`buildPlaybackInfoSections`): what the channel's
 * stream is, what the server does with it and why, how the channel runs on
 * the server since this session joined, what the player measures, and the
 * session id support asks for. Nothing in it is about other viewers.
 */
export function buildLiveInfoSections(
  t: Translate,
  sessionId: string,
  playback: LivePlayback | undefined,
  runtime: LiveRuntimeStats,
  stalls: LiveStalls = { count: 0, ms: 0 },
): PlaybackInfoSection[] {
  const player: PlaybackInfoSection = {
    title: t("web.player.info.section.player"),
    rows: [
      {
        label: t("web.player.info.playerDimensions"),
        value: size(runtime.playerWidth, runtime.playerHeight),
      },
      {
        label: t("web.player.info.videoResolution"),
        value: size(runtime.videoWidth, runtime.videoHeight),
      },
      { label: t("web.tv.live.info.bufferAhead"), value: seconds(t, runtime.bufferAhead) },
      { label: t("web.tv.live.info.behindLive"), value: seconds(t, runtime.behindLive) },
      {
        label: t("web.tv.live.info.stalls"),
        value:
          stalls.count === 0
            ? formatDecimal(0, 0)
            : t("web.tv.live.info.stallsValue", {
                count: stalls.count,
                seconds: formatDecimal(stalls.ms / 1000, 0),
              }),
      },
      {
        label: t("web.player.info.droppedFrames"),
        value: runtime.droppedFrames == null ? DASH : numberText(runtime.droppedFrames),
      },
    ],
  };
  const support: PlaybackInfoSection = {
    title: t("web.tv.live.info.section.support"),
    rows: [{ label: t("web.tv.live.info.session"), value: sessionId }],
  };
  if (!playback) {
    return [
      {
        title: t("web.player.info.section.stream"),
        rows: [{ label: t("web.player.info.playMethod"), value: t("web.tv.live.info.notYet") }],
      },
      player,
      support,
    ];
  }

  const { source, video, audio, health } = playback;
  const sourceRows = [
    {
      label: t("web.tv.live.info.input"),
      value:
        source.input === "hls"
          ? t("web.tv.live.info.inputHls")
          : source.input === "ts"
            ? t("web.tv.live.info.inputTs")
            : DASH,
    },
    {
      label: t("web.player.info.videoCodec"),
      value: videoCodec(source.video_codec, source.video_profile, source.video_level),
    },
    { label: t("web.player.info.videoResolution"), value: size(source.width, source.height) },
    {
      label: t("web.tv.live.info.frameRate"),
      value: source.frame_rate
        ? t("web.tv.live.info.fps", { rate: formatDecimal(source.frame_rate, 2, 0) })
        : DASH,
    },
    {
      label: t("web.tv.live.info.scan"),
      value: source.interlaced
        ? t("web.tv.live.info.interlaced")
        : t("web.tv.live.info.progressive"),
    },
    {
      label: t("web.tv.live.info.format"),
      value:
        source.bit_depth && source.chroma
          ? t("web.tv.live.info.formatValue", { depth: source.bit_depth, chroma: source.chroma })
          : DASH,
    },
    { label: t("web.player.info.audioCodec"), value: codecName(source.audio_codec) || DASH },
    {
      label: t("web.player.info.audioChannels"),
      value: formatChannels(source.audio_channels) || DASH,
    },
    {
      label: t("web.player.info.audioSampleRate"),
      value: formatSampleRate(source.audio_sample_rate, DASH),
    },
    { label: t("web.player.info.bitrate"), value: formatBitrate(source.bitrate_kbps, DASH) },
  ];

  const videoValue =
    video.action === "copy"
      ? t("web.player.info.codec.copy", { codec: codecName(video.codec) })
      : t("web.player.info.codec.transcoded", { codec: codecName(video.codec) });
  const audioValue =
    audio.action === "none"
      ? DASH
      : audio.action === "copy"
        ? t("web.player.info.codec.copy", { codec: codecName(audio.codec) })
        : t("web.player.info.codec.transcoded", { codec: codecName(audio.codec) });
  const streamRows = [
    { label: t("web.player.info.playMethod"), value: liveMethodText(t, playback.method) },
    { label: t("web.player.info.videoCodec"), value: videoValue },
    {
      label: t("web.player.info.videoResolution"),
      value: [
        size(video.width, video.height),
        video.deinterlaced ? t("web.tv.live.info.deinterlaced") : "",
        video.scaled ? t("web.tv.live.info.scaled") : "",
      ]
        .filter(Boolean)
        .join(", "),
    },
    { label: t("web.player.info.audioCodec"), value: audioValue },
    { label: t("web.player.info.audioChannels"), value: formatChannels(audio.channels) || DASH },
    { label: t("web.player.info.bitrate"), value: formatBitrate(health.output_bitrate_kbps, DASH) },
  ];
  // One row a reason: the sentence is the value, so a long one wraps
  // rather than being cut.
  const reasons = playback.reasons.length
    ? playback.reasons.map((reason) => liveReasonText(t, reason))
    : [t("web.tv.live.info.noChange")];
  reasons.forEach((text, i) =>
    streamRows.push({ label: i === 0 ? t("web.tv.live.info.why") : "", value: text }),
  );
  if (playback.replanned) {
    streamRows.push({
      label: t("web.tv.live.info.replanned"),
      value: t("web.tv.live.info.replannedFrom", {
        method: liveMethodText(t, playback.replanned.from),
      }),
    });
  }

  // What this session saw since it joined, and what the server does now.
  const healthRows = [
    { label: t("web.tv.live.info.epochs"), value: numberText(health.restarts) },
    { label: t("web.tv.live.info.redials"), value: numberText(health.reconnects) },
    {
      label: t("web.tv.live.info.speed"),
      value: health.speed
        ? t("web.tv.live.info.speedValue", { speed: formatDecimal(health.speed, 2) })
        : DASH,
    },
  ];
  if (video.action === "transcode") {
    healthRows.push({
      label: t("web.tv.live.info.encoderFps"),
      value: health.encoder_fps
        ? t("web.tv.live.info.fps", { rate: formatDecimal(health.encoder_fps, 1) })
        : DASH,
    });
  }

  return [
    { title: t("web.player.info.section.stream"), rows: streamRows },
    { title: t("web.tv.live.info.section.source"), rows: sourceRows },
    { title: t("web.tv.live.info.section.health"), rows: healthRows },
    player,
    support,
  ];
}
