import { SOFTWARE_HEVC_LIMITS, THREADED_HEVC_LIMITS } from "./codecs";
import { planeBuffer, planePool } from "./planeCopy";
import type { EnginePlaneFrame } from "./protocol";
import type { EngineTransfer, HEVCGPU } from "./source";
import type { SiloHEVCModule } from "./wasm/silo-hevc-decoder.mjs";
import type { SiloHEVCThreadedModule } from "./wasm/silo-hevc-decoder-mt.mjs";

export interface SoftwareHEVCConfig {
  threaded?: boolean;
  hevcGPU?: HEVCGPU;
  description: Uint8Array;
  width: number;
  height: number;
  transfer: EngineTransfer;
  colorSpace?: VideoColorSpaceInit;
}

export type SoftwareHEVCFrame =
  | { kind: "frame"; frame: VideoFrame }
  | { kind: "planes"; planes: EnginePlaneFrame };

export interface SoftwareHEVCDecoder {
  decode(data: Uint8Array, ptsUs: number, durationUs: number): Iterable<SoftwareHEVCFrame>;
  flush(): Iterable<SoftwareHEVCFrame>;
  close(): void;
}

// A playback owns one module. Seeks reuse its heap and idle pthreads, but
// each run opens a new libavcodec decoder to discard its reference pictures.
let single: Promise<SiloHEVCModule> | undefined;
let threaded: Promise<SiloHEVCThreadedModule> | undefined;
let pool: SiloHEVCThreadedModule["PThread"] | undefined;

export function terminateHEVCThreads(): void {
  if (pool) pool.terminateAllThreads();
  // The last seek can be abandoned during startup, before a pool is ready.
  else
    void threaded?.then(
      (module) => module.PThread.terminateAllThreads(),
      () => {},
    );
  pool = undefined;
  threaded = undefined;
}

async function loadSingleModule(): Promise<SiloHEVCModule> {
  try {
    const { default: load } = await import("./wasm/silo-hevc-decoder.mjs");
    return await load();
  } catch (error) {
    // A seek during a failed download may still succeed.
    single = undefined;
    throw error;
  }
}

async function loadThreadedModule(): Promise<SiloHEVCThreadedModule> {
  if (!globalThis.crossOriginIsolated || typeof SharedArrayBuffer === "undefined") {
    throw new Error("Threaded HEVC requires cross-origin isolation.");
  }
  let timer: ReturnType<typeof setTimeout> | undefined;
  const deadline = new Promise<never>((_, reject) => {
    // Fail before the page's startup deadline if a nested worker cannot load.
    timer = setTimeout(() => reject(new Error("Timed out starting HEVC threads.")), 8_000);
  });
  try {
    const loading = (threaded ??= import("./wasm/silo-hevc-decoder-mt.mjs").then(
      ({ default: load }) => load(),
    ));
    // A seek during a failed download may still succeed. A load that only
    // outlasts the deadline stays, so terminateHEVCThreads can close its pool.
    loading.catch(() => {
      if (threaded === loading) threaded = undefined;
    });
    const module = await Promise.race([loading, deadline]);
    if (threaded !== loading) throw new Error("HEVC threads stopped.");
    pool = module.PThread;
    return module;
  } finally {
    clearTimeout(timer);
  }
}

/** Time spent submitting, decoding and copying. Reads and frame-credit
 * waits are outside the sample. A new seek starts a fresh measurement. */
export class HEVCDecodeBudget {
  playbackRate = 1;
  private lastPTS = -Infinity;
  private windowStart = 0;
  private count = 0;
  private decodeMs = 0;
  private msSincePicture = 0;
  private warmed = false;
  private slowWindows = 0;

  get produced(): boolean {
    return this.lastPTS !== -Infinity;
  }

  record(elapsed: number, pts?: number): void {
    this.decodeMs += elapsed;
    // Bound gaps between pictures independently of the 12-picture throughput window.
    this.msSincePicture += elapsed;
    if (this.msSincePicture > 1500) throw new Error("Software HEVC decoding is too slow.");
    if (pts === undefined) return;
    this.msSincePicture = 0;
    if (!Number.isFinite(pts) || pts < this.lastPTS) {
      throw new Error("Invalid HEVC presentation time.");
    }
    this.lastPTS = pts;
    if (this.count === 0) this.windowStart = pts;
    if (this.count === 12) {
      // A fresh decoder fills its reorder buffer and frame-thread queue
      // before emitting a picture. Ignore only that first timing sample.
      const seconds = pts - this.windowStart;
      this.slowWindows =
        this.warmed && this.decodeMs * this.playbackRate > seconds * 1000
          ? this.slowWindows + 1
          : 0;
      this.warmed = true;
      // Measure in presentation order. Allow 2 ms for Matroska rounding.
      if (
        seconds + 0.002 < this.count / SOFTWARE_HEVC_LIMITS.max_frame_rate ||
        this.slowWindows >= 2
      ) {
        throw new Error("The HEVC frame rate exceeds the software decoder's budget.");
      }
      this.windowStart = pts;
      this.count = 0;
      this.decodeMs = 0;
    }
    this.count++;
  }
}

export async function openSoftwareHEVC(
  config: SoftwareHEVCConfig,
  cancelled?: () => boolean,
): Promise<SoftwareHEVCDecoder> {
  const { description, width, height } = config;
  const limits = config.threaded ? THREADED_HEVC_LIMITS : SOFTWARE_HEVC_LIMITS;
  const profile = description[1]! & 31;
  // hvcC stores both component depths minus eight. The HDR shader uploads
  // 16-bit textures, so 8-bit input is only usable on the SDR canvas.
  const depth = 8 + (description[17]! & 7);
  if (
    description.length < 23 ||
    description.length > 1024 * 1024 ||
    description[0] !== 1 ||
    (profile !== 1 && profile !== 2) ||
    (description[16]! & 3) !== 1 ||
    (depth !== 8 && depth !== 10) ||
    (depth === 10 && profile !== 2) ||
    (depth === 8 && config.transfer !== "sdr") ||
    8 + (description[18]! & 7) !== depth ||
    !Number.isInteger(width) ||
    width <= 0 ||
    width > limits.max_width ||
    !Number.isInteger(height) ||
    height <= 0 ||
    height > limits.max_height
  ) {
    throw new Error("Unsupported HEVC decoder configuration");
  }
  const threadedModule = config.threaded ? await loadThreadedModule() : null;
  const module = threadedModule ?? (await (single ??= loadSingleModule()));
  // Multiple seeks can be waiting on the same pool startup.
  if (cancelled?.()) throw new Error("Superseded HEVC start.");
  const pointer = module._malloc(description.length);
  if (!pointer) throw new Error("HEVC configuration allocation failed");
  let handle: number;
  try {
    module.HEAPU8.set(description, pointer);
    handle = module._hevc_open(pointer, description.length, width, height);
  } finally {
    module._free(pointer);
  }
  if (!handle) throw new Error("HEVC parameter sets are missing or unsupported");
  const deferred = config.hevcGPU === "sao" ? threadedModule : null;
  deferred?._hevc_set_defer_sao(handle, 1);

  // The drain can include the whole reorder buffer plus one picture per
  // frame thread. Yield one at a time so frame credits bound the copies.
  function* receive(status: number): Generator<SoftwareHEVCFrame> {
    if (status < 0) throw new Error("HEVC decoder rejected the packet");
    const limit = config.threaded ? 24 : 16;
    for (let count = 0; handle; count++) {
      const bitDepth = module._hevc_receive(handle);
      if (bitDepth === 0) return;
      if (bitDepth !== depth || count >= limit) throw new Error("Invalid HEVC picture");
      yield copyPicture(module, handle, config, bitDepth, deferred);
    }
  }

  return {
    decode(data, ptsUs, durationUs) {
      if (
        !handle ||
        data.length > 8 * 1024 * 1024 ||
        !Number.isSafeInteger(ptsUs) ||
        !Number.isSafeInteger(durationUs) ||
        durationUs < 0
      ) {
        throw new Error("Invalid HEVC packet");
      }
      const packet = module._hevc_packet_buffer(handle, data.length);
      if (!packet) throw new Error("HEVC packet allocation failed");
      module.HEAPU8.set(data, packet);
      return receive(module._hevc_send(handle, ptsUs, durationUs));
    },
    flush() {
      return handle ? receive(module._hevc_drain(handle)) : [];
    },
    close() {
      if (handle) module._hevc_close(handle);
      handle = 0;
    },
  };
}

/** Browsers assume BT.601 below 720 lines and BT.709 from there when a stream
 * names no colours. A frame built with an empty colour space gets BT.601 at any size. */
function sdrColorSpace(
  tagged: VideoColorSpaceInit | undefined,
  height: number,
  fullRange: boolean,
): VideoColorSpaceInit {
  const untagged = height < 720 ? "smpte170m" : "bt709";
  return {
    primaries: tagged?.primaries ?? untagged,
    transfer: tagged?.transfer ?? untagged,
    matrix: tagged?.matrix ?? untagged,
    fullRange,
  };
}

// TypeScript's DOM types predate the ten-bit formats.
const TEN_BIT_FORMAT = "I420P10" as VideoPixelFormat;
let tenBitFrames: boolean | undefined;

/** Firefox has no ten-bit VideoFrame. The 2D canvas shows eight bits either way. */
function supportsTenBitFrames(): boolean {
  if (tenBitFrames === undefined) {
    try {
      const init = { format: TEN_BIT_FORMAT, codedWidth: 2, codedHeight: 2 };
      new VideoFrame(new Uint16Array(6), { ...init, timestamp: 0 }).close();
      tenBitFrames = true;
    } catch {
      tenBitFrames = false;
    }
  }
  return tenBitFrames;
}

// FFmpeg pads each row. Copy only the visible samples directly into the
// transferable buffer, without staging another frame in the WASM heap.
function copyPicture(
  module: SiloHEVCModule,
  handle: number,
  config: SoftwareHEVCConfig,
  bitDepth: number,
  deferred: SiloHEVCThreadedModule | null,
): SoftwareHEVCFrame {
  const { width, colorSpace } = config;
  const height = module._hevc_height(handle);
  const chromaWidth = Math.ceil(width / 2);
  const chromaHeight = Math.ceil(height / 2);
  const bytes = bitDepth === 10 ? 2 : 1;
  // WebGPU buffer-to-texture transfers require 256-byte row pitches.
  const pitch = (size: number) => (config.hevcGPU ? (size + 255) & ~255 : size);
  const yStride = pitch(width * bytes);
  const uvStride = pitch(chromaWidth * bytes);
  const ySize = yStride * height;
  const uvSize = uvStride * chromaHeight;
  const offsets: [number, number, number] = [0, ySize, ySize + uvSize];
  const strides: [number, number, number] = [yStride, uvStride, uvStride];
  // Keep the small CTU grid in the same transferable buffer as the image.
  // The AVFrame and its side data are reused on the next receive.
  const grid = deferred?._hevc_sao(handle) ?? 0;
  const shift = grid ? deferred!._hevc_sao_log2_ctb_size(handle) : 0;
  if (grid && (shift < 4 || shift > 6)) throw new Error("Invalid HEVC coding tree size");
  const ctuSize = 1 << shift;
  const gridOffset = (ySize + 2 * uvSize + 3) & ~3;
  const gridBytes = grid ? 24 * Math.ceil(width / ctuSize) * Math.ceil(height / ctuSize) : 0;
  const buffer = planeBuffer(gridOffset + gridBytes);
  const target = new Uint8Array(buffer);
  const heap = module.HEAPU8;
  if (grid) {
    if (grid < 0 || grid + gridBytes > heap.length) throw new Error("Invalid HEVC filter grid");
    target.set(heap.subarray(grid, grid + gridBytes), gridOffset);
  }
  for (let i = 0; i < 3; ++i) {
    const src = module._hevc_plane(handle, i);
    const stride = module._hevc_stride(handle, i);
    const size = (i ? chromaWidth : width) * bytes;
    const rows = i ? chromaHeight : height;
    if (!src || stride < size || src + (rows - 1) * stride + size > heap.length)
      throw new Error("Invalid HEVC plane");
    if (stride === size && strides[i] === size) {
      target.set(heap.subarray(src, src + rows * size), offsets[i]!);
    } else {
      for (let row = 0; row < rows; ++row) {
        const start = src + row * stride;
        target.set(heap.subarray(start, start + size), offsets[i]! + row * strides[i]!);
      }
    }
  }
  const timestamp = module._hevc_pts(handle);
  const duration = module._hevc_duration(handle);
  const range = module._hevc_range(handle);
  const fullRange = range === 0 ? colorSpace?.fullRange === true : range === 2;
  if (config.transfer === "sdr" && !config.hevcGPU) {
    let format: VideoPixelFormat = "I420";
    let data = buffer;
    if (bitDepth === 10 && supportsTenBitFrames()) format = TEN_BIT_FORMAT;
    else if (bitDepth === 10) {
      const samples = new Uint16Array(buffer, 0, (ySize + 2 * uvSize) / 2);
      const narrow = new Uint8Array(samples.length);
      for (let i = 0; i < samples.length; i++) narrow[i] = samples[i]! >> 2;
      planePool.push(buffer);
      data = narrow.buffer;
    }
    const init = {
      format,
      codedWidth: width,
      codedHeight: height,
      timestamp,
      duration,
      colorSpace: sdrColorSpace(colorSpace, height, fullRange),
      transfer: [data],
    };
    return { kind: "frame", frame: new VideoFrame(data, init) };
  }
  return {
    kind: "planes",
    planes: {
      sao: grid
        ? { ctuSize, params: new Uint32Array(buffer, gridOffset, gridBytes / 4) }
        : undefined,
      timestamp: timestamp / 1e6,
      duration: duration / 1e6,
      bitDepth,
      fullRange,
      width,
      height,
      chromaWidth,
      chromaHeight,
      buffer,
      offsets,
      strides,
    },
  };
}
