/// <reference types="@webgpu/types" />
import { ENGINE_PCM_CODECS, FFMPEG_AUDIO_CODECS } from "./codecs";
import { isSoftwareAdapter } from "./gpuAdapter";
import { isChromiumUserAgent } from "../utils/browser";

/**
 * What the browser decode engine can play on this browser, in the server's
 * codec and container vocabulary.
 *
 * These are `declared` claims like the rest of the web capability block: a
 * WebCodecs `isConfigSupported` answer, not a decode of real media. A source
 * that passes here and still fails to decode reports a typed failure, and the
 * server replans onto a packaged route (see docs/architecture/web-decode-engine.md).
 */
export interface EngineCapabilities {
  containers: string[];
  videoCodecs: string[];
  audioCodecs: string[];
  /** Normal 8-bit decode support does not prove support for the HDR profiles. */
  hdrVideoCodecs: string[];
  /** The active graphics output and the extended canvas both passed. */
  hdrOutput?: boolean;
  /** HEVC on this engine uses the bounded FFmpeg decoder instead of WebCodecs. */
  softwareHEVC?: boolean;
  /** Eligible for a separate threaded decoder above 1080p. */
  threadedHEVC?: boolean;
  /**
   * HDR sources can be tone-mapped for the display: the WebGPU presenter
   * compiled and drew through both of its paths, or, when that check was still
   * running at playback start, a hardware adapter was found and nothing had
   * failed yet (see `supportsHDRPresentation`).
   */
  hdr: boolean;
}

/** Containers Mediabunny demuxes with random access over HTTP ranges. */
const ENGINE_CONTAINERS = ["mkv", "mp4"];

/** Server codec name → a representative WebCodecs configuration to probe. */
const VIDEO_PROBES: Record<string, VideoDecoderConfig> = {
  h264: { codec: "avc1.640028", codedWidth: 1920, codedHeight: 1080 },
  hevc: { codec: "hev1.1.6.L120.90", codedWidth: 1920, codedHeight: 1080 },
  av1: { codec: "av01.0.08M.08", codedWidth: 1920, codedHeight: 1080 },
  vp9: { codec: "vp09.00.40.08", codedWidth: 1920, codedHeight: 1080 },
  vp8: { codec: "vp8", codedWidth: 1920, codedHeight: 1080 },
};

const HDR_VIDEO_PROBES: Record<string, string> = {
  h264: "avc1.6e0028",
  hevc: "hev1.2.4.L120.B0",
  av1: "av01.0.08M.10",
  vp9: "vp09.02.40.10",
};

/**
 * A FLAC STREAMINFO header (48 kHz, stereo, 16-bit). WebCodecs requires the
 * stream header as `description` before it will answer for FLAC at all.
 */
function flacDescription(): Uint8Array {
  const header = new Uint8Array(4 + 4 + 34);
  header.set([0x66, 0x4c, 0x61, 0x43], 0); // "fLaC"
  header.set([0x80, 0, 0, 34], 4); // last metadata block, STREAMINFO, 34 bytes
  const info = header.subarray(8);
  info.set([0x10, 0x00, 0x10, 0x00], 0); // min/max block size 4096
  // Sample rate (20 bits), channels - 1 (3 bits), bits per sample - 1 (5 bits).
  const sampleRate = 48_000;
  info[10] = (sampleRate >> 12) & 0xff;
  info[11] = (sampleRate >> 4) & 0xff;
  info[12] = ((sampleRate & 0x0f) << 4) | (1 << 1) | (15 >> 4);
  info[13] = (15 & 0x0f) << 4;
  return header;
}

const WEBCODECS_AUDIO_PROBES: Record<string, () => AudioDecoderConfig> = {
  aac: () => ({ codec: "mp4a.40.2", sampleRate: 48_000, numberOfChannels: 2 }),
  opus: () => ({ codec: "opus", sampleRate: 48_000, numberOfChannels: 2 }),
  vorbis: () => ({ codec: "vorbis", sampleRate: 48_000, numberOfChannels: 2 }),
  mp3: () => ({ codec: "mp3", sampleRate: 48_000, numberOfChannels: 2 }),
  flac: () => ({
    codec: "flac",
    sampleRate: 48_000,
    numberOfChannels: 2,
    description: flacDescription(),
  }),
};

function runtimeAvailable(): boolean {
  return (
    typeof window !== "undefined" &&
    window.isSecureContext === true &&
    typeof Worker !== "undefined" &&
    typeof VideoDecoder !== "undefined" &&
    typeof EncodedVideoChunk !== "undefined" &&
    typeof AudioContext !== "undefined" &&
    typeof AudioWorkletNode !== "undefined" &&
    typeof WebAssembly !== "undefined"
  );
}

async function supportsVideo(config: VideoDecoderConfig): Promise<boolean> {
  try {
    return (await VideoDecoder.isConfigSupported(config)).supported === true;
  } catch {
    return false;
  }
}

async function supportsAudio(config: AudioDecoderConfig): Promise<boolean> {
  if (typeof AudioDecoder === "undefined") return false;
  try {
    return (await AudioDecoder.isConfigSupported(config)).supported === true;
  } catch {
    return false;
  }
}

/**
 * Playback start waits on the probe, so a GPU or decoder query that never
 * answers must not hold it: past this, the page plays without the engine.
 * The codec answers and the HDR answer are each bounded by it, so a slow GPU
 * never costs the codec answers.
 */
export const PROBE_TIMEOUT_MS = 4_000;

/**
 * How long, once a hardware adapter is found, playback start waits for the
 * rest of the HDR check before trusting the adapter alone.
 */
export const HDR_CHECK_GRACE_MS = 1_000;

/** The full HDR check's answer, once it has a definite one; later probes use it. */
let presenterVerdict: boolean | undefined;
/** The HDR check found a hardware adapter, even if only after its deadline. */
let hardwareAdapter = false;

/** Codecs the browser decodes at ten bits, including answers that came after the grace. */
const tenBitCodecs = new Set<string>();

/** The HDR answer as it stands: the full check's, else whether there is a hardware adapter. */
function hdrAnswer(): boolean {
  return presenterVerdict ?? hardwareAdapter;
}

/** `work`, or `fallback()` once `ms` pass first. */
function withDeadline<T>(work: Promise<T>, ms: number, fallback: () => T): Promise<T> {
  let timer: ReturnType<typeof setTimeout> | undefined;
  const deadline = new Promise<T>((resolve) => {
    timer = setTimeout(() => resolve(fallback()), ms);
  });
  return Promise.race([work, deadline]).finally(() => clearTimeout(timer));
}

/**
 * Whether the WebGPU presenter works here: a hardware adapter, a device, the
 * shaders compiled, and a picture drawn through each path (`probePresenter`).
 * The presenter is loaded only once an adapter is found, so pages that never
 * turn the engine on do not carry it.
 *
 * Creating the device and compiling takes milliseconds on most systems and
 * seconds on a cold GPU process with some Linux Vulkan drivers, while every
 * playback start, SDR included, waits for this answer. So once a hardware
 * adapter is found, the rest of the check gets `HDR_CHECK_GRACE_MS`; past
 * that, and as long as nothing has failed, the adapter is answer enough, as
 * it was before the full check existed. The presenter reports any failure at
 * runtime, and what the check learns after its deadline applies to the
 * probes after it.
 */
async function supportsHDRPresentation(): Promise<boolean> {
  const gpu = (navigator as Navigator & { gpu?: GPU }).gpu;
  if (!gpu) return false;
  let adapterFound!: () => void;
  const found = new Promise<void>((resolve) => (adapterFound = resolve));
  const check = (async (): Promise<boolean | null> => {
    const adapter = await gpu.requestAdapter();
    if (!adapter || isSoftwareAdapter(adapter)) return false;
    hardwareAdapter = true;
    adapterFound();
    const { probePresenter } = await import("./renderers");
    return probePresenter(adapter);
  })()
    // A chunk that failed to load says nothing about the presenter.
    .catch(() => null)
    .then((verdict) => {
      if (verdict !== null) presenterVerdict = verdict;
      return hdrAnswer();
    });
  const afterGrace = found.then(() => withDeadline(check, HDR_CHECK_GRACE_MS, hdrAnswer));
  return withDeadline(Promise.race([check, afterGrace]), PROBE_TIMEOUT_MS, hdrAnswer);
}

/** The extended canvas worked on this GPU. Whether the display shows it is the caller's check. */
let extendedOutput = false;

/** Check extended output separately from the page's SDR presenter. A missing
 * or late answer can never enable it, and only success is kept, so playback
 * starts on an HDR display do not each wait for the GPU. */
export async function probeExtendedOutput(): Promise<boolean> {
  if (extendedOutput) return true;
  if (!runtimeAvailable() || !navigator.gpu) return false;
  const check = async () => {
    const adapter = await navigator.gpu.requestAdapter();
    if (!adapter || isSoftwareAdapter(adapter)) return false;
    const { probeExtendedCanvas } = await import("./renderers");
    extendedOutput = await probeExtendedCanvas(adapter);
    return extendedOutput;
  };
  return withDeadline(
    check().catch(() => false),
    PROBE_TIMEOUT_MS,
    () => false,
  );
}

/** Keep the decoder off small/mobile devices and out of startup downloads.
 * This module returns a v128 value using SIMD instructions. */
function canRunSoftwareHEVC(): boolean {
  if (!/Linux|Macintosh/.test(navigator.userAgent) || /Android|Mobile/.test(navigator.userAgent))
    return false;
  if (!(navigator.hardwareConcurrency >= 4) || typeof VideoFrame === "undefined") return false;
  const simd = [
    0, 97, 115, 109, 1, 0, 0, 0, 1, 5, 1, 96, 0, 1, 123, 3, 2, 1, 0, 10, 10, 1, 8, 0, 65, 0, 253,
    15, 253, 98, 11,
  ];
  return WebAssembly.validate(new Uint8Array(simd));
}

// A shared WebAssembly heap is usable only in an isolated document. Probe
// with one page, leaving the full decoder and its memory off the startup path.
function canRunThreadedHEVC(): boolean {
  const memory = (navigator as Navigator & { deviceMemory?: number }).deviceMemory;
  if (
    !navigator.userAgent.includes("Linux") ||
    !isChromiumUserAgent(navigator.userAgent) ||
    navigator.hardwareConcurrency < 8 ||
    (memory !== undefined && memory < 8) ||
    !globalThis.crossOriginIsolated ||
    typeof SharedArrayBuffer === "undefined"
  )
    return false;
  try {
    const heap = new WebAssembly.Memory({ initial: 1, maximum: 1, shared: true });
    return heap.buffer instanceof SharedArrayBuffer;
  } catch {
    return false;
  }
}

async function probeCodecs(): Promise<Omit<EngineCapabilities, "hdr" | "hdrVideoCodecs"> | null> {
  const [videoResults, audioResults] = await Promise.all([
    Promise.all(
      Object.entries(VIDEO_PROBES).map(
        async ([codec, config]) => [codec, await supportsVideo(config)] as const,
      ),
    ),
    Promise.all(
      Object.entries(WEBCODECS_AUDIO_PROBES).map(
        async ([codec, config]) => [codec, await supportsAudio(config())] as const,
      ),
    ),
    Promise.all(
      Object.entries(HDR_VIDEO_PROBES).map(([name, codec]) =>
        withDeadline(
          supportsVideo({ codec, codedWidth: 1920, codedHeight: 1080 }).then((ok) => {
            if (ok) tenBitCodecs.add(name);
          }),
          HDR_CHECK_GRACE_MS,
          () => {},
        ),
      ),
    ),
  ]);
  const videoCodecs = videoResults.filter(([, ok]) => ok).map(([codec]) => codec);
  const softwareHEVC = !videoCodecs.includes("hevc") && canRunSoftwareHEVC();
  if (softwareHEVC) {
    videoCodecs.push("hevc");
    tenBitCodecs.add("hevc");
  }
  if (videoCodecs.length === 0) return null;
  return {
    containers: [...ENGINE_CONTAINERS],
    videoCodecs,
    softwareHEVC,
    threadedHEVC: softwareHEVC && canRunThreadedHEVC(),
    audioCodecs: [
      ...audioResults.filter(([, ok]) => ok).map(([codec]) => codec),
      ...FFMPEG_AUDIO_CODECS,
      ...ENGINE_PCM_CODECS,
    ],
  };
}

async function probe(): Promise<EngineCapabilities | null> {
  if (!runtimeAvailable()) return null;
  const hdr = supportsHDRPresentation();
  const codecs = await withDeadline(
    probeCodecs().catch(() => null),
    PROBE_TIMEOUT_MS,
    () => null,
  );
  return codecs && withLateAnswers({ ...codecs, hdr: await hdr, hdrVideoCodecs: [] });
}

/** Brings a probe up to date with the answers that can still arrive once it has settled. */
function withLateAnswers(probed: EngineCapabilities): EngineCapabilities {
  const hdr = hdrAnswer();
  const hdrVideoCodecs = probed.videoCodecs.filter((codec) => tenBitCodecs.has(codec));
  if (probed.hdr === hdr && probed.hdrVideoCodecs.length === hdrVideoCodecs.length) return probed;
  return { ...probed, hdr, hdrVideoCodecs };
}

let probePromise: Promise<EngineCapabilities | null> | null = null;
let cachedCapabilities: EngineCapabilities | null = null;
let capabilitiesResolved = false;

/** Synchronous snapshot of the prewarmed browser decode engine probe. */
export function getCachedEngineCapabilities(): {
  settled: boolean;
  capabilities: EngineCapabilities | null;
} {
  if (!capabilitiesResolved) return { settled: false, capabilities: null };
  return { settled: true, capabilities: cachedCapabilities && withLateAnswers(cachedCapabilities) };
}

/**
 * Probes once per page; the answers do not change while the page lives,
 * except that an HDR or ten-bit decoder check still running at playback start
 * settles for the calls after it (the player calls this each time it opens).
 */
export function probeEngineCapabilities(): Promise<EngineCapabilities | null> {
  probePromise ??= probe()
    .catch(() => null)
    .then((result) => {
      cachedCapabilities = result;
      capabilitiesResolved = true;
      return result;
    });
  return probePromise.then((capabilities) => capabilities && withLateAnswers(capabilities));
}

export function resetEngineCapabilitiesForTests(): void {
  probePromise = null;
  cachedCapabilities = null;
  capabilitiesResolved = false;
  presenterVerdict = undefined;
  hardwareAdapter = false;
  extendedOutput = false;
  tenBitCodecs.clear();
}
