import type { SiloHEVCModule } from "./silo-hevc-decoder.mjs";

export interface SiloHEVCThreadedModule extends SiloHEVCModule {
  PThread: { terminateAllThreads(): void };
  _hevc_set_defer_sao(handle: number, enable: number): void;
  _hevc_sao(handle: number): number;
  _hevc_sao_log2_ctb_size(handle: number): number;
}

export default function createSiloHEVCDecoder(): Promise<SiloHEVCThreadedModule>;
