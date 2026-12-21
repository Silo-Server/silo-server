// Emscripten exports from web/wasm/hevc-decoder/bridge.c.
export interface SiloHEVCModule {
  HEAPU8: Uint8Array;
  _malloc(size: number): number;
  _free(pointer: number): void;
  _hevc_open(config: number, size: number, width: number, height: number): number;
  _hevc_close(decoder: number): void;
  _hevc_packet_buffer(decoder: number, size: number): number;
  _hevc_send(decoder: number, ptsUs: number, durationUs: number): number;
  _hevc_drain(decoder: number): number;
  _hevc_receive(decoder: number): number;
  _hevc_height(decoder: number): number;
  _hevc_pts(decoder: number): number;
  _hevc_duration(decoder: number): number;
  _hevc_range(decoder: number): number;
  _hevc_plane(decoder: number, plane: number): number;
  _hevc_stride(decoder: number, plane: number): number;
}

export default function createSiloHEVCDecoder(): Promise<SiloHEVCModule>;
