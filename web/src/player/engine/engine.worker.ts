/// <reference lib="webworker" />
/**
 * The engine's decode worker: demuxes the original file over HTTP ranges,
 * decodes video with WebCodecs and audio with WebCodecs, the bundled FFmpeg
 * decoders, or a PCM unpacker, and streams the results out. Video frames go to
 * the page for presentation; audio goes straight to the audio worklet through
 * a MessagePort, so the page's main thread never touches PCM.
 *
 * Decoding is credit-driven. The page releases each video frame after drawing
 * it, and the worklet reports how much audio it has played; the pumps wait
 * whenever too much is outstanding. A seek starts a new generation: older
 * pumps notice and stop, and everything they already sent is dropped on
 * arrival.
 */
import {
  ALL_FORMATS,
  EncodedPacketSink,
  Input,
  UrlSource,
  type EncodedPacket,
  type InputAudioTrack,
  type InputVideoTrack,
} from "mediabunny";
import {
  createAudioDecoder,
  createAudioMixer,
  readAudioFacts,
  matchVideoTrack,
  serverVideoCodec,
  toBytes,
  type AudioDecoderAdapter,
  type AudioFacts,
  type DecodedAudio,
} from "./decoderAdapters";
import { isFFmpegAudioCodec } from "./codecs";
import { avcLengthSize } from "./h264";
import { type HevcPreparation, prepareHevcAccessUnit, prepareHevcTrack } from "./hevc";
import { createMeteredFetch } from "./mediaFetch";
import { findStartPacket, PacketReadError, readPackets } from "./packetReader";
import { IMPORT_COLOR_TAG, pictureColorOf } from "./pictureColor";
import {
  ENGINE_READ_FAILED,
  ENGINE_VIDEO_DECODE_FAILED,
  type PageToWorkerMessage,
  type WorkerToPageMessage,
  type WorkerToWorkletMessage,
  type WorkletToWorkerMessage,
} from "./protocol";
import { RangeReader } from "./rangeReader";
import { openReaderSource } from "./readerSource";
import { redactStreamUrls, type EngineSourceSpec } from "./source";
import { copyPlanes, planePool, RAW_PLANE_FORMATS } from "./planeCopy";
import type { SoftwareHEVCConfig, SoftwareHEVCFrame } from "./softwareHEVC";
import { videoStarts, type VideoStart } from "./videoStart";

const scope = self as unknown as DedicatedWorkerGlobalScope;

/** Decoded frames handed to the page and not yet released. */
const MAX_FRAMES_IN_FLIGHT = 6;
const MAX_VIDEO_DECODE_QUEUE = 4;
/** Audio decoded ahead of what the worklet has played. */
const AUDIO_AHEAD_SECONDS = 1.5;
/**
 * TrueHD can only start at a major sync, and the FFmpeg decoders all need a
 * frame or two of history, so they start a little before the target and the
 * excess is trimmed.
 */
const FFMPEG_PREROLL_SECONDS = 0.5;
const URL_CACHE_BYTES = 96 * 1024 * 1024;
/** Audio sent to the worklet before the page may report the position playable. */
const AUDIO_BUFFERED_SECONDS = 0.08;

export const ENGINE_FAILURES = {
  open: "browser_engine_open_failed",
  videoUnsupported: "browser_engine_video_unsupported",
  videoDecode: ENGINE_VIDEO_DECODE_FAILED,
  audioDecode: "browser_engine_audio_decode_failed",
  audioTrack: "browser_engine_audio_track_mismatch",
  read: ENGINE_READ_FAILED,
} as const;

class EngineFailure extends Error {
  constructor(
    readonly classification: string,
    message: string,
  ) {
    super(message);
  }
}

/** Resolves every pending wait() on the next wake(). */
class Waker {
  private waiters: Array<() => void> = [];
  wait(): Promise<void> {
    return new Promise((resolve) => this.waiters.push(resolve));
  }
  wake(): void {
    const waiters = this.waiters;
    this.waiters = [];
    for (const resolve of waiters) resolve();
  }
}

let source: EngineSourceSpec | null = null;
/** The range reader, when the page named a stripe URL and the server serves ranges; else null. */
let reader: RangeReader | null = null;
/** The `start` messages seen; the first is the initial one, a later one a seek. */
let startsSeen = 0;
let input: Input | null = null;
let videoTrack: InputVideoTrack | null = null;
let audioTrack: InputAudioTrack | null = null;
/** Audio track facts, read once with Mediabunny's async getters. */
let audioFacts: AudioFacts | null = null;
let videoConfig: VideoDecoderConfig | null = null;
let verifyVideoCrop = false;
let softwareConfig: SoftwareHEVCConfig | null = null;
/**
 * Container time at player position 0. The server counts positions from the
 * start of the file, as ffmpeg's seeks do, so a file whose packets begin at
 * 10 s plays its first picture at 0. Never below 0: Mediabunny marks samples
 * before 0 (such as audio priming) as not for presentation.
 */
let timelineOrigin = 0;
/** How each HEVC access unit is prepared before decode, or null when it is passed as is. */
let hevcPreparation: HevcPreparation | null = null;
/** NAL length-field size of an H.264 track, or null for any other video. */
let h264LengthSize: number | null = null;
let audioOutput: { port: MessagePort; channels: number; sampleRate: number } | null = null;

let generation = -1;
let framesInFlight = 0;
let audioPostedSeconds = 0;
let audioConsumedSeconds = 0;
const waker = new Waker();
let closeWebCodecsVideo: (() => void) | null = null;
let closeSoftwareVideo: (() => void) | null = null;
let activeAudioDecoder: AudioDecoderAdapter | null = null;

function post(message: WorkerToPageMessage, transfer: Transferable[] = []): void {
  scope.postMessage(message, transfer);
}

const metered = createMeteredFetch(post);

function fail(run: number | null, error: unknown, fallback: string): void {
  if (run !== null && run !== generation) return;
  let classification = fallback;
  if (error instanceof EngineFailure) classification = error.classification;
  else if (error instanceof PacketReadError) classification = ENGINE_FAILURES.read;
  const message = redactStreamUrls(
    error instanceof Error ? error.message : String(error),
    source?.url,
  );
  post({ type: "error", generation: run, classification, message });
}

function wrongVideoTrack(): EngineFailure {
  return new EngineFailure(
    ENGINE_FAILURES.videoUnsupported,
    "The first video track does not match the planned stream.",
  );
}

async function open(spec: EngineSourceSpec): Promise<void> {
  source = spec;
  const options = {
    // Mediabunny's cache or the range reader's store keeps what was read, and
    // each play gets a new stream URL, so the HTTP cache cannot serve a later play.
    requestInit: { headers: spec.headers, cache: "no-store" as const },
    maxCacheSize: URL_CACHE_BYTES,
    getRetryDelay: (attempts: number, _error?: unknown, _url?: unknown, quiet?: boolean) => {
      // A failed read is the transport failing; the page treats it as an outage rather than a
      // slow link, unless the range no longer serves the current position (only the reader says).
      if (!quiet) post({ type: "read-failed" });
      return attempts < 4 ? Math.min(4, 0.5 * 2 ** attempts) : null;
    },
  };
  reader = spec.parallelRangeUrl
    ? new RangeReader({
        url: spec.url,
        stripeUrl: spec.parallelRangeUrl,
        requestInit: options.requestInit,
        storeBytes: URL_CACHE_BYTES,
        getRetryDelay: options.getRetryDelay,
        metered,
      })
    : null;
  let videoTracks: InputVideoTrack[];
  try {
    const ranged = reader && (await openReaderSource(reader));
    // No stripe URL, or the reader disposed itself: the server ignores Range.
    if (!ranged) reader = null;
    input = new Input({
      formats: ALL_FORMATS,
      source: ranged ?? new UrlSource(spec.url, { ...options, fetchFn: metered.fetch }),
    });
    // The server plans from the first video stream in file order. The
    // demuxer's preferred stream can be a different angle or Dolby Vision layer.
    videoTracks = await input.getVideoTracks();
  } catch (error) {
    throw new EngineFailure(ENGINE_FAILURES.open, `Could not read the file: ${String(error)}`);
  }
  videoTrack = videoTracks[0] ?? null;
  if (!videoTrack) throw new EngineFailure(ENGINE_FAILURES.open, "The file has no video track.");
  const videoCodec = await serverVideoCodec(videoTrack, spec.video.stripDolbyVision);
  const codedWidth = await videoTrack.getCodedWidth();
  const codedHeight = await videoTrack.getCodedHeight();
  const software = spec.video.softwareHEVC;
  const { width, height } = spec.video;
  const match = matchVideoTrack(
    spec.video,
    videoCodec,
    codedWidth,
    codedHeight,
    videoTracks.length,
  );
  if (!match) throw wrongVideoTrack();
  verifyVideoCrop = match === "check-crop";

  if (spec.audio) {
    const tracks = await input.getAudioTracks();
    const track = tracks[spec.audio.ordinal] ?? null;
    audioFacts = track ? await readAudioFacts(track, spec.audio.codec, spec.container) : null;
    if (!audioFacts) {
      throw new EngineFailure(
        ENGINE_FAILURES.audioTrack,
        `Audio track ${spec.audio.ordinal} is not the ${spec.audio.codec} track the plan selected.`,
      );
    }
    audioTrack = track;
  }

  timelineOrigin = Math.max(0, await input.getFirstTimestamp());

  const config = await videoTrack.getDecoderConfig();
  if (!config) {
    throw new EngineFailure(
      ENGINE_FAILURES.videoUnsupported,
      "The video track has no decoder configuration.",
    );
  }
  // Read before the re-tag below replaces what the stream says.
  const color = pictureColorOf(config);
  let transfer = spec.video.transfer;
  if (spec.video.transferUnknown) {
    // Legacy HDR rows assume PQ. Use the stream when possible, and never
    // drive an extended-range output from that assumption alone.
    const tagged = config.colorSpace?.transfer as string | null | undefined;
    if (tagged === "pq" || tagged === "hlg") transfer = tagged;
    else if (spec.video.output === "hdr") {
      throw new EngineFailure(ENGINE_FAILURES.videoUnsupported, "The HDR transfer is unknown.");
    }
  }
  const retagColor = transfer !== "sdr" && !software;
  if (retagColor) {
    // Tag HDR frames as BT.709/sRGB so that a GPU-backed frame imported as an
    // external texture keeps its PQ/HLG-encoded R'G'B' values: the browser
    // then applies only the YUV matrix, and the engine's shader decodes the
    // transfer and converts the gamut itself. Frames copied out as planes
    // ignore the tag.
    config.colorSpace = {
      ...IMPORT_COLOR_TAG,
      // TypeScript's DOM types predate the BT.2020 matrix value.
      matrix: config.colorSpace?.matrix ?? ("bt2020-ncl" as VideoMatrixCoefficients),
      fullRange: config.colorSpace?.fullRange ?? false,
    };
  }
  let description = config.description ? toBytes(config.description) : null;
  hevcPreparation = null;
  if (videoCodec === "hevc" && description) {
    // HDR: Chromium tags HEVC frames with the SPS's colour description, not the config's.
    const track = prepareHevcTrack(description, {
      stripDolbyVision: spec.video.stripDolbyVision,
      retagColor,
    });
    config.description = description = track.description;
    hevcPreparation = track.units;
  }
  if (spec.video.stripDolbyVision && !hevcPreparation) {
    throw new EngineFailure(
      ENGINE_FAILURES.videoUnsupported,
      "The Dolby Vision base layer cannot be isolated.",
    );
  }
  softwareConfig = null;
  if (software) {
    if (!description) {
      throw new EngineFailure(ENGINE_FAILURES.videoUnsupported, "Missing HEVC configuration.");
    }
    softwareConfig = { description, width, height, transfer, colorSpace: config.colorSpace };
  } else if (!(await VideoDecoder.isConfigSupported(config)).supported) {
    throw new EngineFailure(
      ENGINE_FAILURES.videoUnsupported,
      `This browser cannot decode ${config.codec}.`,
    );
  }
  videoConfig = config;
  h264LengthSize = videoCodec === "h264" ? avcLengthSize(description) : null;

  let duration = spec.durationSeconds ?? 0;
  if (!(duration > 0)) duration = (await input.computeDuration()) - timelineOrigin;

  post({
    type: "ready",
    info: {
      durationSeconds: duration,
      video: {
        codedWidth,
        codedHeight,
        // Already turned by the rotation; the presenter turns the pictures to match.
        displayWidth: await videoTrack.getDisplayWidth(),
        displayHeight: await videoTrack.getDisplayHeight(),
        rotation: await videoTrack.getRotation(),
        flip: await videoTrack.getFlip(),
        color,
        transfer,
      },
      audio: audioFacts,
    },
  });
}

/** A packet's position on the player timeline, in seconds. */
function playerTime(packet: EncodedPacket): number {
  return packet.timestamp - timelineOrigin;
}

function stopRun(): void {
  closeWebCodecsVideo?.();
  closeWebCodecsVideo = null;
  closeSoftwareVideo?.();
  closeSoftwareVideo = null;
  const audio = activeAudioDecoder;
  activeAudioDecoder = null;
  audio?.close();
}

/**
 * Starts run `run` at `position`, in the message handler, so a throw reaches the page as a worker
 * error. A seek on the range reader publishes the run first, so the old run's reads, which
 * `reader.seek()` makes fail, are dropped as stale; the pumps start once the reads Mediabunny
 * restarts from its queue have failed too, unless a newer run or `close` came.
 */
function start(run: number, position: number, seek: boolean): void {
  stopRun();
  generation = run;
  framesInFlight = 0;
  audioPostedSeconds = 0;
  audioConsumedSeconds = 0;
  waker.wake();
  if (seek && reader) {
    void reader.seek().then(() => run === generation && startPumps(run, position));
    return;
  }
  startPumps(run, position);
}

/** Starts the decode pumps; each reports its own failure. */
function startPumps(run: number, position: number): void {
  // Restarting a hardware decoder cannot recover a rejected software route.
  void runVideo(run, position).catch((error: unknown) =>
    fail(
      run,
      error,
      softwareConfig ? ENGINE_FAILURES.videoUnsupported : ENGINE_FAILURES.videoDecode,
    ),
  );
  if (audioTrack && audioOutput) {
    void runAudio(run, position).catch((error: unknown) =>
      fail(run, error, ENGINE_FAILURES.audioDecode),
    );
  }
}

async function runVideo(run: number, position: number): Promise<void> {
  const sink = new EncodedPacketSink(videoTrack!);
  const starts = videoStarts(
    sink,
    position + timelineOrigin,
    h264LengthSize,
    () => run !== generation,
  );
  for (;;) {
    const next = (await findStartPacket("video", () => starts.next()))!;
    if (run !== generation) return;
    if (next.done) {
      if (next.value === "no-keys" && !softwareConfig) {
        post({ type: "video-ended", generation: run });
      } else {
        const message = "The browser cannot start decoding this video near the position.";
        fail(run, new EngineFailure(ENGINE_FAILURES.videoUnsupported, message), "");
      }
      return;
    }
    if (softwareConfig) {
      return decodeSoftwareVideo(run, position, sink, next.value.packet, softwareConfig);
    }
    if ((await decodeVideo(run, position, sink, next.value)) === "done") return;
  }
}

function videoData(packet: EncodedPacket): Uint8Array {
  return hevcPreparation
    ? prepareHevcAccessUnit(packet.data, hevcPreparation.lengthSize, hevcPreparation.options)
    : packet.data;
}

function discardSoftwareFrame(picture: SoftwareHEVCFrame): void {
  if (picture.kind === "frame") picture.frame.close();
  else if (planePool.length < MAX_FRAMES_IN_FLIGHT) planePool.push(picture.planes.buffer);
}

/** One software decoder per seek. Only this route downloads the HEVC module. */
async function decodeSoftwareVideo(
  run: number,
  position: number,
  sink: EncodedPacketSink,
  start: EncodedPacket,
  config: SoftwareHEVCConfig,
): Promise<void> {
  const { openSoftwareHEVC } = await import("./softwareHEVC");
  if (run !== generation) return;
  const decoder = await openSoftwareHEVC(config);
  if (run !== generation) {
    decoder.close();
    return;
  }
  let decodeMs = 0;
  let warmed = false;
  let slowWindows = 0;
  let windowStart = 0;
  let count = 0;
  let lastPTS = -Infinity;
  let packetsWithoutOutput = 0;
  // A resume in an audio tail needs a first picture to become playable.
  // Keep the last preroll picture until a newer picture arrives or we drain.
  let preroll: SoftwareHEVCFrame | undefined;
  let sentPicture = false;
  const releasePreroll = () => {
    if (preroll) discardSoftwareFrame(preroll);
    preroll = undefined;
  };
  // A seek can cancel this run while its next packet read is still pending.
  const close = () => {
    releasePreroll();
    decoder.close();
  };
  closeSoftwareVideo = close;

  const sendPicture = (picture: SoftwareHEVCFrame) => {
    if (picture.kind === "planes") {
      post({ type: "planes", generation: run, planes: picture.planes }, [picture.planes.buffer]);
    } else {
      post({ type: "frame", generation: run, frame: picture.frame }, [picture.frame]);
    }
    framesInFlight++;
    sentPicture = true;
  };

  const deliver = async (pictures: SoftwareHEVCFrame[]) => {
    let index = 0;
    try {
      // Allow twice the HEVC limit of 16 buffered pictures for reordering.
      if (pictures.length > 0) packetsWithoutOutput = 0;
      else if (++packetsWithoutOutput > 32) throw new Error("HEVC decoder produced no pictures.");
      if (decodeMs > 1500) throw new Error("Software HEVC decoding is too slow.");
      for (; index < pictures.length; index++) {
        if (run !== generation) return;
        const picture = pictures[index]!;
        const pts =
          picture.kind === "frame" ? picture.frame.timestamp / 1e6 : picture.planes.timestamp;
        const duration =
          picture.kind === "frame" ? (picture.frame.duration ?? 0) / 1e6 : picture.planes.duration;
        if (!Number.isFinite(pts) || pts < lastPTS) {
          throw new Error("Invalid HEVC presentation time.");
        }
        lastPTS = pts;
        // Measure presentation order, not packet order. Allow 2 ms for
        // Matroska timestamp rounding. Reads and frame-credit waits cost no decode time.
        if (count === 0) windowStart = pts;
        if (count === 12) {
          const seconds = pts - windowStart;
          // A fresh decoder fills its reorder buffer before emitting a frame.
          // Ignore that first timing sample, then require sustained overload.
          slowWindows = warmed && decodeMs > seconds * 1000 ? slowWindows + 1 : 0;
          warmed = true;
          if (seconds + 0.002 < count / 30 || slowWindows >= 2) {
            throw new Error("The HEVC frame rate exceeds the software decoder's budget.");
          }
          windowStart = pts;
          count = 0;
          decodeMs = 0;
        }
        count++;
        releasePreroll();
        if (pts < position && pts + duration <= position) {
          if (!sentPicture) preroll = picture;
          else discardSoftwareFrame(picture);
          continue;
        }
        while (run === generation && framesInFlight >= MAX_FRAMES_IN_FLIGHT) await waker.wait();
        if (run !== generation) return;
        sendPicture(picture);
      }
    } finally {
      // Cancellation or rejection can leave a partially delivered drain.
      for (; index < pictures.length; index++) discardSoftwareFrame(pictures[index]!);
    }
  };

  try {
    let workSinceYield = 0;
    for await (const packet of readPackets("video", sink, start)) {
      while (run === generation && framesInFlight >= MAX_FRAMES_IN_FLIGHT) await waker.wait();
      if (run !== generation) return;
      const pts = Math.round(playerTime(packet) * 1e6);
      const duration = Math.round(packet.duration * 1e6);
      // Apply the decoder's size cap before any Dolby Vision preprocessing.
      if (packet.data.byteLength > 8 * 1024 * 1024) throw new Error("Oversized HEVC packet.");
      const before = performance.now();
      const pictures = decoder.decode(videoData(packet), pts, duration);
      const elapsed = performance.now() - before;
      decodeMs += elapsed;
      workSinceYield += elapsed;
      await deliver(pictures);
      if (run !== generation) return;
      // Cached preroll can otherwise monopolize the worker through a long GOP.
      if (workSinceYield > 32) {
        await new Promise<void>((resolve) => setTimeout(resolve, 0));
        workSinceYield = 0;
        if (run !== generation) return;
      }
    }
    if (run !== generation) return;
    await deliver(decoder.flush());
    if (run !== generation) return;
    if (lastPTS === -Infinity) throw new Error("HEVC decoder produced no pictures.");
    if (preroll) {
      sendPicture(preroll);
      preroll = undefined;
    }
    post({ type: "video-ended", generation: run });
  } finally {
    if (closeSoftwareVideo === close) {
      closeSoftwareVideo = null;
      close();
    }
  }
}

/**
 * Decodes video from `start` until the end of the run. Resolves "rejected"
 * when the decoder failed on the stream from a recovery point before it
 * decoded any picture, so the caller can start earlier instead of failing.
 */
async function decodeVideo(
  run: number,
  position: number,
  sink: EncodedPacketSink,
  start: VideoStart,
): Promise<"done" | "rejected"> {
  const config = videoConfig!;
  const startPacket = start.packet;
  // Leading pictures follow a recovery point in decode order and show before
  // it. They reference the GOP before, which was not decoded, and show
  // before the position, so none is decoded.
  const skipBefore = start.recoveryPoint ? startPacket.timestamp : -Infinity;
  let decodedPicture = false;
  let rejected = false;
  let cropMismatch = false;

  // Frames are handed over strictly in output order; copying planes is async.
  let delivery = Promise.resolve();
  const usePlanes = source!.video.transfer !== "sdr";
  let preroll: VideoFrame | null = null;
  let sentPicture = false;
  const deliver = (frame: VideoFrame) => {
    sentPicture = true;
    preroll = null;
    framesInFlight += 1;
    delivery = delivery.then(async () => {
      if (run !== generation) {
        frame.close();
        return;
      }
      if (usePlanes && frame.format && RAW_PLANE_FORMATS.test(frame.format)) {
        try {
          const planes = await copyPlanes(frame);
          frame.close();
          if (run !== generation) {
            planePool.push(planes.buffer);
            return;
          }
          post({ type: "planes", generation: run, planes }, [planes.buffer]);
          return;
        } catch {
          // Some GPU-backed frames report a format they cannot copy; fall
          // through and hand the frame over for import instead.
        }
      }
      post({ type: "frame", generation: run, frame }, [frame]);
    });
  };
  const decoder = new VideoDecoder({
    output: (frame) => {
      if (run !== generation) {
        frame.close();
        return;
      }
      // visibleRect is in source pixels, before rotation or pixel aspect ratio.
      if (
        !decodedPicture &&
        verifyVideoCrop &&
        (frame.visibleRect?.width !== source!.video.width ||
          frame.visibleRect.height !== source!.video.height)
      ) {
        cropMismatch = true;
        frame.close();
        decoder.close();
        waker.wake();
        fail(run, wrongVideoTrack(), "");
        return;
      }
      decodedPicture = true;
      preroll?.close();
      if ((frame.timestamp + (frame.duration ?? 0)) / 1e6 <= position - 0.001) {
        // Keep a picture if the resume position falls in an audio-only tail.
        if (sentPicture) frame.close();
        else preroll = frame;
        return;
      }
      deliver(frame);
    },
    error: (error) => {
      if (start.recoveryPoint && !decodedPicture && run === generation) {
        rejected = true;
        waker.wake();
        return;
      }
      fail(run, error, ENGINE_FAILURES.videoDecode);
    },
  });
  closeWebCodecsVideo = () => {
    preroll?.close();
    if (decoder.state !== "closed") decoder.close();
  };
  decoder.addEventListener("dequeue", () => waker.wake());
  decoder.configure(config);

  for await (const packet of readPackets("video", sink, startPacket)) {
    while (
      run === generation &&
      decoder.state !== "closed" &&
      (framesInFlight >= MAX_FRAMES_IN_FLIGHT || decoder.decodeQueueSize >= MAX_VIDEO_DECODE_QUEUE)
    ) {
      await waker.wait();
    }
    if (run !== generation) return "done";
    if (decoder.state === "closed") return rejected ? "rejected" : "done";
    if (packet.timestamp < skipBefore) continue;
    const chunk = new EncodedVideoChunk({
      type: packet.type,
      timestamp: Math.round(playerTime(packet) * 1e6),
      duration: Math.round(packet.duration * 1e6),
      data: videoData(packet),
    });
    try {
      decoder.decode(chunk);
    } catch (error) {
      // A browser that does not take a recovery point as a key rejects the
      // first chunk here, with a DataError, instead of through `error`.
      const dataError = error instanceof Error && error.name === "DataError";
      if (!start.recoveryPoint || decodedPicture || !dataError) throw error;
      decoder.close();
      return "rejected";
    }
  }
  if (run !== generation) return "done";
  if (decoder.state === "closed") return rejected ? "rejected" : "done";
  try {
    await decoder.flush();
  } catch (error) {
    if (cropMismatch) return "done"; // Closing on the first output aborts an in-flight flush.
    if (rejected) return "rejected";
    throw error;
  }
  if (run === generation && preroll) deliver(preroll);
  await delivery;
  if (run === generation) post({ type: "video-ended", generation: run });
  return "done";
}

async function runAudio(run: number, position: number): Promise<void> {
  const track = audioTrack!;
  const output = audioOutput!;
  const codec = source!.audio!.codec;
  const sink = new EncodedPacketSink(track);
  const preroll = isFFmpegAudioCodec(codec) ? FFMPEG_PREROLL_SECONDS : 0;
  const startPacket = await findStartPacket(
    "audio",
    async () =>
      (await sink.getPacket(Math.max(0, position - preroll) + timelineOrigin)) ??
      (await sink.getFirstPacket()),
  );
  if (run !== generation) return;
  const send = (message: WorkerToWorkletMessage, transfer: Transferable[] = []) =>
    output.port.postMessage(message, transfer);
  if (!startPacket) {
    throw new EngineFailure(ENGINE_FAILURES.audioDecode, "The selected audio track is empty.");
  }

  const decoder = await createAudioDecoder(codec, track, audioFacts!, (error) =>
    fail(run, error, ENGINE_FAILURES.audioDecode),
  );
  if (run !== generation) {
    decoder.close();
    return;
  }
  activeAudioDecoder = decoder;
  const mix = createAudioMixer(position, output);
  const emit = (decoded: DecodedAudio) => {
    if (run !== generation) return;
    const chunk = mix(decoded);
    if (!chunk) return;
    const { timestamp, samples } = chunk;
    const wasBuffered = audioPostedSeconds >= AUDIO_BUFFERED_SECONDS;
    audioPostedSeconds += samples.length / output.channels / output.sampleRate;
    send({ type: "pcm", generation: run, timestamp, samples }, [samples.buffer]);
    if (!wasBuffered && audioPostedSeconds >= AUDIO_BUFFERED_SECONDS) {
      post({ type: "audio-buffered", generation: run });
    }
  };

  let hasAudioAtPosition = false;
  for await (const packet of readPackets("audio", sink, startPacket)) {
    while (run === generation && audioPostedSeconds - audioConsumedSeconds > AUDIO_AHEAD_SECONDS) {
      await waker.wait();
    }
    if (run !== generation) return;
    const timestamp = playerTime(packet);
    if (timestamp >= position) hasAudioAtPosition = true;
    for (const decoded of await decoder.decode(packet, timestamp)) emit(decoded);
  }
  if (run !== generation) return;
  for (const decoded of await decoder.flush()) emit(decoded);
  if (run !== generation) return;
  // A seek past the last audio packet can legitimately end with only video.
  if (hasAudioAtPosition && audioPostedSeconds === 0) {
    throw new EngineFailure(ENGINE_FAILURES.audioDecode, "The selected audio produced no samples.");
  }
  send({ type: "end", generation: run });
  post({ type: "audio-ended", generation: run });
}

scope.onmessage = (event: MessageEvent<PageToWorkerMessage>) => {
  const message = event.data;
  switch (message.type) {
    case "open":
      void open(message.source).catch((error: unknown) => fail(null, error, ENGINE_FAILURES.open));
      return;
    case "audio-output":
      audioOutput = {
        port: message.port,
        channels: message.channels,
        sampleRate: message.sampleRate,
      };
      message.port.onmessage = (portEvent: MessageEvent<WorkletToWorkerMessage>) => {
        const report = portEvent.data;
        if (report.type === "consumed" && report.generation === generation) {
          audioConsumedSeconds = report.consumedSeconds;
          waker.wake();
        }
      };
      return;
    case "start":
      // The first start follows the open; a later one is a seek.
      start(message.generation, message.position, startsSeen++ > 0);
      return;
    case "frame-released":
      if (message.generation === generation && framesInFlight > 0) {
        framesInFlight -= 1;
        waker.wake();
      }
      return;
    case "planes-released":
      if (planePool.length < MAX_FRAMES_IN_FLIGHT) planePool.push(message.buffer);
      return;
    case "close":
      generation += 1;
      stopRun();
      waker.wake();
      // Disposing the Input disposes the reader it reads; this covers a reader no Input owns yet.
      input?.dispose();
      input = null;
      reader?.dispose();
      scope.close();
      return;
  }
};
