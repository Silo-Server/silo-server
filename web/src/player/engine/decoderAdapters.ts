/**
 * Decoder configuration and audio conversion for the worker. All three audio
 * paths produce planar samples at player time and share the same output mix.
 */
import type { EncodedPacket, InputAudioTrack, InputVideoTrack } from "mediabunny";
import type { EngineSourceSpec } from "./source";
import type { EngineMediaInfo } from "./protocol";
import wasmUrl from "./wasm/silo-audio-decoders.wasm?url";
import {
  continuousAudioStart,
  defaultSpeakers,
  LinearResampler,
  mixMatrix,
  mixToInterleaved,
  SERVER_PCM_FORMATS,
  speakersFromMask,
  unpackPCM,
  type PCMFormat,
  type PreviousAudioFrame,
} from "./audioMix";
import {
  isFFmpegAudioCodec,
  type FFmpegAudioCodec,
  SOFTWARE_HEVC_LIMITS,
  THREADED_HEVC_LIMITS,
} from "./codecs";
import {
  FFmpegAudioDecoder,
  loadFFmpegAudioDecoders,
  type DecodedAudioFrame,
} from "./ffmpegAudioDecoder";

export type AudioFacts = NonNullable<EngineMediaInfo["audio"]>;

export interface DecodedAudio {
  planes: Float32Array[];
  sampleRate: number;
  speakers: number[];
  timestamp: number;
}

export interface AudioDecoderAdapter {
  decode(packet: EncodedPacket, timestamp: number): Promise<DecodedAudio[]>;
  flush(): Promise<DecodedAudio[]>;
  close(): void;
}

export function toBytes(source: AllowSharedBufferSource): Uint8Array {
  // SharedArrayBuffer is not even defined without cross-origin isolation, so
  // only views and plain buffers are told apart.
  return ArrayBuffer.isView(source)
    ? new Uint8Array(source.buffer, source.byteOffset, source.byteLength)
    : new Uint8Array(source);
}

/** Only the scanner can establish that a Dolby Vision track has a usable base. */
export async function serverVideoCodec(track: InputVideoTrack, stripDolbyVision: boolean) {
  const codec = await track.getCodec();
  if (codec === "hevc" && !stripDolbyVision) {
    const entry = await track.getInternalCodecId();
    if (typeof entry === "string" && /^(dvh1|dvhe)$/i.test(entry)) return null;
  }
  return codec === "avc" ? "h264" : codec;
}

/** Server codec name from Mediabunny, a Matroska ID or an MP4 sample entry. */
async function serverAudioCodec(track: InputAudioTrack): Promise<string> {
  const codec = await track.getCodec();
  if (codec) {
    if (codec.startsWith("pcm-")) {
      const entry = Object.entries(SERVER_PCM_FORMATS).find(([, format]) => format === codec);
      return entry ? entry[0] : codec;
    }
    return codec;
  }
  const id = String((await track.getInternalCodecId()) ?? "").toUpperCase();
  if (id === "MLPA" || id.startsWith("A_TRUEHD")) return "truehd";
  if (id.startsWith("A_MLP")) return "mlp";
  if (id.startsWith("A_DTS")) return "dts";
  return id.toLowerCase();
}

export async function readAudioFacts(
  track: InputAudioTrack,
  codec: string,
  container: string,
): Promise<AudioFacts | null> {
  if ((await serverAudioCodec(track)) !== codec) return null;
  let sampleRate = await track.getSampleRate();
  // mlpa stores Hz as an integer. A demuxer treating it as the usual MP4
  // 16.16 field reports 48000 Hz as 0.732421875, which AudioContext rejects.
  if (codec === "truehd" && container === "mp4" && sampleRate < 8_000) {
    sampleRate *= 65_536;
  }
  return {
    sampleRate,
    channels: await track.getNumberOfChannels(),
  };
}

function webCodecsAudioDecoder(
  config: AudioDecoderConfig,
  onError: (error: DOMException) => void,
): AudioDecoderAdapter {
  let ready: DecodedAudio[] = [];
  const decoder = new AudioDecoder({
    output: (data) => {
      const planes: Float32Array[] = [];
      for (let channel = 0; channel < data.numberOfChannels; channel++) {
        const plane = new Float32Array(data.numberOfFrames);
        data.copyTo(plane, { planeIndex: channel, format: "f32-planar" });
        planes.push(plane);
      }
      ready.push({
        planes,
        sampleRate: data.sampleRate,
        speakers: defaultSpeakers(data.numberOfChannels),
        timestamp: data.timestamp / 1e6,
      });
      data.close();
    },
    error: onError,
  });
  decoder.configure(config);
  const take = () => {
    const out = ready;
    ready = [];
    return out;
  };
  return {
    async decode(packet, timestamp) {
      decoder.decode(
        new EncodedAudioChunk({
          type: "key",
          timestamp: Math.round(timestamp * 1e6),
          duration: Math.round(packet.duration * 1e6),
          data: packet.data,
        }),
      );
      // Let the decoder run ahead a few packets rather than flushing each one.
      while (decoder.decodeQueueSize > 8) {
        await new Promise((resolve) =>
          decoder.addEventListener("dequeue", resolve, { once: true }),
        );
      }
      return take();
    },
    async flush() {
      if (decoder.state === "configured") await decoder.flush();
      return take();
    },
    close() {
      if (decoder.state !== "closed") decoder.close();
    },
  };
}

async function ffmpegAudioDecoder(
  codec: FFmpegAudioCodec,
  track: InputAudioTrack,
  facts: AudioFacts,
): Promise<AudioDecoderAdapter> {
  const module = await loadFFmpegAudioDecoders({ locateFile: () => wasmUrl });
  const config = await track.getDecoderConfig().catch(() => null);
  const extradata = config?.description ? toBytes(config.description) : null;
  const decoder = new FFmpegAudioDecoder(
    module,
    codec,
    facts.sampleRate,
    facts.channels,
    extradata,
  );
  const convert =
    (packetTimestamp: number) =>
    (frame: DecodedAudioFrame): DecodedAudio => ({
      planes: frame.channels,
      sampleRate: frame.sampleRate,
      speakers: speakersFromMask(frame.channelMask, frame.channels.length),
      timestamp: frame.timestampUs === null ? packetTimestamp : frame.timestampUs / 1e6,
    });
  return {
    async decode(packet, timestamp) {
      return decoder.decode(packet.data, timestamp * 1e6).map(convert(timestamp));
    },
    async flush() {
      return decoder.drain().map(convert(0));
    },
    close() {
      decoder.close();
    },
  };
}

function pcmAudioDecoder(format: PCMFormat, facts: AudioFacts): AudioDecoderAdapter {
  const { channels, sampleRate } = facts;
  return {
    async decode(packet, timestamp) {
      return [
        {
          planes: unpackPCM(packet.data, format, channels),
          sampleRate,
          speakers: defaultSpeakers(channels),
          timestamp,
        },
      ];
    },
    async flush() {
      return [];
    },
    close() {},
  };
}

export async function createAudioDecoder(
  codec: string,
  track: InputAudioTrack,
  facts: AudioFacts,
  onError: (error: DOMException) => void,
): Promise<AudioDecoderAdapter> {
  if (isFFmpegAudioCodec(codec)) return ffmpegAudioDecoder(codec, track, facts);
  const pcm = SERVER_PCM_FORMATS[codec];
  if (pcm) return pcmAudioDecoder(pcm, facts);
  const config = await track.getDecoderConfig();
  if (!config) throw new Error(`No decoder configuration for ${codec}.`);
  return webCodecsAudioDecoder(config, onError);
}

/** Trim preroll, resample and interleave for this generation's worklet. */
export function createAudioMixer(position: number, output: AudioFacts) {
  let mix: { key: string; matrix: Float32Array } | null = null;
  let resampler: LinearResampler | null = null;
  let previous: PreviousAudioFrame | null = null;

  return (decoded: DecodedAudio) => {
    let planes = decoded.planes;
    const frames = planes[0]?.length ?? 0;
    if (frames === 0) return;
    let timestamp = continuousAudioStart(decoded.timestamp, previous);
    const end = timestamp + frames / decoded.sampleRate;
    previous = { stamped: decoded.timestamp, end };
    if (end <= position) return;
    if (timestamp < position) {
      const skip = Math.min(frames, Math.round((position - timestamp) * decoded.sampleRate));
      planes = planes.map((plane) => plane.subarray(skip));
      timestamp = position;
    }
    if (decoded.sampleRate !== output.sampleRate) {
      resampler ??= new LinearResampler(decoded.sampleRate, output.sampleRate, planes.length);
      planes = resampler.process(planes);
    }
    const key = `${decoded.speakers.join(",")}>${output.channels}`;
    if (mix?.key !== key) mix = { key, matrix: mixMatrix(decoded.speakers, output.channels) };
    const samples = mixToInterleaved(planes, mix.matrix, output.channels);
    if (samples.length === 0) return;
    return { timestamp, samples };
  };
}

/** The scanner reports visible pixels. A container can include the last
 * coding block's padding. Only the decoder can confirm that crop. */
export function matchVideoTrack(
  video: EngineSourceSpec["video"],
  codec: string | null,
  codedWidth: number,
  codedHeight: number,
  count: number,
): "match" | "check-crop" | null {
  if (codec !== video.codec) return null;
  const { width, height, threadedHEVC, softwareHEVC } = video;
  if (!softwareHEVC) {
    const sameSize =
      (width <= 0 || codedWidth === width) && (height <= 0 || codedHeight === height);
    if (count === 1 || sameSize) return "match";
    // H.264 can code pairs of macroblock rows. HEVC uses blocks up to 64 pixels.
    const block = codec === "h264" ? 32 : codec === "hevc" ? 64 : 0;
    const fits = (visible: number, coded: number) =>
      visible > 0 && coded >= visible && coded - visible < block;
    return fits(width, codedWidth) && fits(height, codedHeight) ? "check-crop" : null;
  }
  // The software decoder verifies the visible dimensions in FFmpeg.
  const limits = threadedHEVC ? THREADED_HEVC_LIMITS : SOFTWARE_HEVC_LIMITS;
  const padded =
    (height === 1080 && codedHeight === 1088) || (height === 2160 && codedHeight === 2176);
  return codec === "hevc" &&
    width > 0 &&
    width === codedWidth &&
    width <= limits.max_width &&
    height > 0 &&
    height <= limits.max_height &&
    (height === codedHeight || padded)
    ? "match"
    : null;
}
