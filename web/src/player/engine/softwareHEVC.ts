import { SOFTWARE_HEVC_LIMITS } from "./codecs";
import { planeBuffer, planePool } from "./planeCopy";
import type { EnginePlaneFrame } from "./protocol";
import type { EngineTransfer } from "./source";
import createSiloHEVCDecoder, { type SiloHEVCModule } from "./wasm/silo-hevc-decoder.mjs";

export interface SoftwareHEVCConfig {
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
  decode(data: Uint8Array, ptsUs: number, durationUs: number): SoftwareHEVCFrame[];
  flush(): SoftwareHEVCFrame[];
  close(): void;
}

// The worker imports this module only for the software route. Reuse its heap
// across seeks, each of which gets a fresh libavcodec decoder.
let modulePromise: Promise<SiloHEVCModule> | undefined;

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
      // Ignore the initial timing sample while the decoder fills its reorder buffer.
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

export async function openSoftwareHEVC(config: SoftwareHEVCConfig): Promise<SoftwareHEVCDecoder> {
  const { description, width, height } = config;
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
    width > 1920 ||
    !Number.isInteger(height) ||
    height <= 0 ||
    height > 1088
  ) {
    throw new Error("Unsupported HEVC decoder configuration");
  }
  modulePromise ??= createSiloHEVCDecoder().catch((error: unknown) => {
    modulePromise = undefined;
    throw error;
  });
  const module = await modulePromise;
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

  function receive(status: number): SoftwareHEVCFrame[] {
    if (status < 0) throw new Error("HEVC decoder rejected the packet");
    const frames: SoftwareHEVCFrame[] = [];
    try {
      for (;;) {
        const bitDepth = module._hevc_receive(handle);
        if (bitDepth === 0) return frames;
        // A conforming HEVC decoded picture buffer holds at most 16 pictures.
        if (bitDepth !== depth || frames.length >= 16) throw new Error("Invalid HEVC picture");
        frames.push(copyPicture(module, handle, config, bitDepth));
      }
    } catch (error) {
      for (const picture of frames) if (picture.kind === "frame") picture.frame.close();
      throw error;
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
): SoftwareHEVCFrame {
  const { width, colorSpace } = config;
  const height = module._hevc_height(handle);
  const chromaWidth = Math.ceil(width / 2);
  const chromaHeight = Math.ceil(height / 2);
  const bytes = bitDepth === 10 ? 2 : 1;
  const ySize = width * height * bytes;
  const uvSize = chromaWidth * chromaHeight * bytes;
  const offsets: [number, number, number] = [0, ySize, ySize + uvSize];
  const strides: [number, number, number] = [
    width * bytes,
    chromaWidth * bytes,
    chromaWidth * bytes,
  ];
  const buffer = planeBuffer(ySize + 2 * uvSize);
  const target = new Uint8Array(buffer);
  const heap = module.HEAPU8;
  for (let i = 0; i < 3; ++i) {
    const src = module._hevc_plane(handle, i);
    const stride = module._hevc_stride(handle, i);
    const size = strides[i]!;
    const rows = i ? chromaHeight : height;
    if (!src || stride < size || src + (rows - 1) * stride + size > heap.length)
      throw new Error("Invalid HEVC plane");
    if (stride === size) {
      target.set(heap.subarray(src, src + rows * size), offsets[i]!);
    } else {
      for (let row = 0; row < rows; ++row) {
        const start = src + row * stride;
        target.set(heap.subarray(start, start + size), offsets[i]! + row * size);
      }
    }
  }
  const timestamp = module._hevc_pts(handle);
  const duration = module._hevc_duration(handle);
  const range = module._hevc_range(handle);
  const fullRange = range === 0 ? colorSpace?.fullRange === true : range === 2;
  if (config.transfer === "sdr") {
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
