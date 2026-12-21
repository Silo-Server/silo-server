import type { SiloHEVCModule } from "./silo-hevc-decoder.mjs";

export interface SiloHEVCThreadedModule extends SiloHEVCModule {
  PThread: { terminateAllThreads(): void };
}

export default function createSiloHEVCDecoder(): Promise<SiloHEVCThreadedModule>;
