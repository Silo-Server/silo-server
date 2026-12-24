import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  PROBE_TIMEOUT_MS,
  probeEngineCapabilities,
  resetEngineCapabilitiesForTests,
} from "./capabilities";

const presenter = vi.hoisted(() => ({
  extended: vi.fn<() => Promise<boolean>>(),
  probe: vi.fn<(adapter: unknown) => Promise<boolean | null>>(),
}));
vi.mock("./renderers", () => ({
  probePresenter: presenter.probe,
  probeExtendedCanvas: presenter.extended,
}));

function stubRuntime(gpu?: { requestAdapter: () => Promise<unknown> }) {
  vi.stubGlobal("isSecureContext", true);
  vi.stubGlobal("Worker", class {});
  vi.stubGlobal("EncodedVideoChunk", class {});
  vi.stubGlobal("AudioContext", class {});
  vi.stubGlobal("AudioWorkletNode", class {});
  vi.stubGlobal("VideoDecoder", { isConfigSupported: async () => ({ supported: true }) });
  vi.stubGlobal("navigator", { ...navigator, gpu });
}

const hardware = { info: { isFallbackAdapter: false } };

describe("probeEngineCapabilities", () => {
  beforeEach(() => {
    presenter.probe.mockReset();
    presenter.extended.mockReset();
  });

  afterEach(() => {
    resetEngineCapabilitiesForTests();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it("gives up on a probe that never answers so playback can start", async () => {
    vi.useFakeTimers();
    stubRuntime();
    vi.stubGlobal("VideoDecoder", { isConfigSupported: () => new Promise(() => {}) });

    const result = probeEngineCapabilities();
    let settled = false;
    void result.then(() => (settled = true));
    // The decoder query hangs, so only the timeout can settle the probe.
    await vi.advanceTimersByTimeAsync(PROBE_TIMEOUT_MS - 1);
    expect(settled).toBe(false);
    await vi.advanceTimersByTimeAsync(1);
    await expect(result).resolves.toBeNull();
  });

  it("claims HDR only once the presenter has drawn through both paths", async () => {
    stubRuntime({ requestAdapter: async () => hardware });
    presenter.probe.mockResolvedValue(true);
    await expect(probeEngineCapabilities()).resolves.toMatchObject({ hdr: true });
    expect(presenter.probe).toHaveBeenCalledWith(hardware);
  });

  it("leaves HDR off when the presenter fails its check", async () => {
    // probePresenter answers false for a shader the browser rejects, among others.
    stubRuntime({ requestAdapter: async () => hardware });
    presenter.probe.mockResolvedValue(false);
    await expect(probeEngineCapabilities()).resolves.toMatchObject({ hdr: false });
  });

  it("distinguishes 8-bit decoder support from the codecs that can supply HDR pictures", async () => {
    stubRuntime({ requestAdapter: async () => hardware });
    vi.stubGlobal("VideoDecoder", {
      isConfigSupported: async ({ codec }: VideoDecoderConfig) => ({
        supported: codec.startsWith("av01") || codec.startsWith("hev1.1"),
      }),
    });
    presenter.probe.mockResolvedValue(true);
    await expect(probeEngineCapabilities()).resolves.toMatchObject({
      videoCodecs: ["hevc", "av1"],
      hdrVideoCodecs: ["av1"],
    });
  });
});
