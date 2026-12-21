/**
 * Codec vocabulary shared by the engine's capability probe and its worker. It
 * is kept apart from the decoders so the probe can name them without pulling
 * the WebAssembly glue into the page bundle.
 */

/** Codecs the bundled FFmpeg build decodes (see web/wasm/audio-decoders). */
export const FFMPEG_AUDIO_CODECS = ["ac3", "eac3", "dts", "truehd", "mlp"] as const;
export type FFmpegAudioCodec = (typeof FFMPEG_AUDIO_CODECS)[number];

export function isFFmpegAudioCodec(codec: string): codec is FFmpegAudioCodec {
  return (FFMPEG_AUDIO_CODECS as readonly string[]).includes(codec);
}

/** Uncompressed PCM the worker converts itself, without a decoder. */
export const ENGINE_PCM_CODECS = [
  "pcm_s16le",
  "pcm_s16be",
  "pcm_s24le",
  "pcm_s24be",
  "pcm_s32le",
  "pcm_s32be",
  "pcm_f32le",
  "pcm_f64le",
] as const;

/** Limits of the single-threaded, on-demand HEVC decoder. */
export const SOFTWARE_HEVC_LIMITS = {
  codec: "hevc",
  hardware: false,
  profiles: ["main", "main 10", "main10"],
  bit_depths: [8, 10],
  max_width: 1920,
  max_height: 1080,
  max_frame_rate: 30,
};

/** The larger decoder uses frame threads and a separate shared heap. */
export const THREADED_HEVC_LIMITS = {
  ...SOFTWARE_HEVC_LIMITS,
  max_width: 3840,
  max_height: 2160,
};
