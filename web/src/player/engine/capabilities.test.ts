import { renderHook } from "@testing-library/react";
import { useBrowserEngineCapabilities } from "../hooks/useBrowserEngine";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  HDR_CHECK_GRACE_MS,
  PROBE_TIMEOUT_MS,
  probeEngineCapabilities,
  probeExtendedOutput,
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

  it("does not hold a presenter chunk that failed to load against the presenter", async () => {
    stubRuntime({ requestAdapter: async () => hardware });
    presenter.probe.mockRejectedValue(new Error("Failed to fetch dynamically imported module"));
    await expect(probeEngineCapabilities()).resolves.toMatchObject({ hdr: true });
  });

  it("leaves HDR off without WebGPU or with only a software adapter", async () => {
    stubRuntime();
    await expect(probeEngineCapabilities()).resolves.toMatchObject({ hdr: false });
    resetEngineCapabilitiesForTests();
    stubRuntime({ requestAdapter: async () => ({ info: { isFallbackAdapter: true } }) });
    await expect(probeEngineCapabilities()).resolves.toMatchObject({ hdr: false });
    expect(presenter.probe).not.toHaveBeenCalled();
  });

  it("trusts a hardware adapter once the rest of the check runs past its grace", async () => {
    vi.useFakeTimers();
    stubRuntime({ requestAdapter: async () => hardware });
    let finish!: (works: boolean) => void;
    presenter.probe.mockReturnValue(new Promise((resolve) => (finish = resolve)));

    const first = probeEngineCapabilities();
    let settled = false;
    void first.then(() => (settled = true));
    // Every playback start waits for this, so a slow GPU costs a second at most.
    await vi.advanceTimersByTimeAsync(HDR_CHECK_GRACE_MS - 1);
    expect(settled).toBe(false);
    await vi.advanceTimersByTimeAsync(1);
    await expect(first).resolves.toMatchObject({ hdr: true, videoCodecs: expect.any(Array) });

    // The check's own answer applies to the probes after it.
    finish(false);
    await vi.advanceTimersByTimeAsync(0);
    await expect(probeEngineCapabilities()).resolves.toMatchObject({ hdr: false });
  });

  it("keeps no verdict from a check that ended without one", async () => {
    // A device lost during the check says nothing about the presenter.
    stubRuntime({ requestAdapter: async () => hardware });
    presenter.probe.mockResolvedValue(null);
    await expect(probeEngineCapabilities()).resolves.toMatchObject({ hdr: true });
    await expect(probeEngineCapabilities()).resolves.toMatchObject({ hdr: true });
  });

  it("does not claim HDR when even the adapter has not answered by the deadline", async () => {
    vi.useFakeTimers();
    stubRuntime({ requestAdapter: () => new Promise(() => {}) });
    const result = probeEngineCapabilities();
    await vi.advanceTimersByTimeAsync(PROBE_TIMEOUT_MS);
    await expect(result).resolves.toMatchObject({ hdr: false });
  });

  it("trusts an adapter that answered after the deadline from the next probe on", async () => {
    vi.useFakeTimers();
    let answer!: (adapter: unknown) => void;
    stubRuntime({ requestAdapter: () => new Promise((resolve) => (answer = resolve)) });
    // The rest of the check never finishes.
    presenter.probe.mockReturnValue(new Promise(() => {}));
    const first = probeEngineCapabilities();
    await vi.advanceTimersByTimeAsync(PROBE_TIMEOUT_MS);
    await expect(first).resolves.toMatchObject({ hdr: false });

    answer(hardware);
    await vi.advanceTimersByTimeAsync(0);
    await expect(probeEngineCapabilities()).resolves.toMatchObject({ hdr: true });
  });

  it("uses a lazy software fallback only when desktop WebCodecs lacks HEVC", async () => {
    stubRuntime();
    vi.stubGlobal("VideoFrame", class {});
    vi.stubGlobal("navigator", {
      userAgent: "Mozilla/5.0 (X11; Linux x86_64)",
      hardwareConcurrency: 8,
    });
    vi.stubGlobal("VideoDecoder", {
      isConfigSupported: async ({ codec }: VideoDecoderConfig) => ({
        supported: codec.startsWith("av01"),
      }),
    });
    await expect(probeEngineCapabilities()).resolves.toMatchObject({
      softwareHEVC: true,
      videoCodecs: ["av1", "hevc"],
      hdrVideoCodecs: ["av1", "hevc"],
    });
    resetEngineCapabilitiesForTests();
    vi.stubGlobal("VideoDecoder", { isConfigSupported: async () => ({ supported: true }) });
    expect((await probeEngineCapabilities())?.softwareHEVC).toBeFalsy();
  });

  it("offers Vorbis in Matroska only when the worker can decode it", async () => {
    stubRuntime();
    vi.stubGlobal("AudioDecoder", {
      isConfigSupported: async ({ codec }: AudioDecoderConfig) => ({
        supported: codec === "vorbis",
      }),
    });
    expect((await probeEngineCapabilities())?.audioCodecs).toContain("vorbis");
    resetEngineCapabilitiesForTests();
    vi.stubGlobal("AudioDecoder", undefined);
    expect((await probeEngineCapabilities())?.audioCodecs).not.toContain("vorbis");
  });

  it("requires isolation, shared memory and enough CPUs for threaded HEVC", async () => {
    stubRuntime();
    vi.stubGlobal("VideoFrame", class {});
    vi.stubGlobal("VideoDecoder", { isConfigSupported: async () => ({ supported: false }) });
    const linux = {
      userAgent: "Mozilla/5.0 (X11; Linux x86_64) Chrome/159.0",
      hardwareConcurrency: 16,
    };
    vi.stubGlobal("navigator", linux);
    vi.stubGlobal("crossOriginIsolated", false);
    const probe = () => {
      resetEngineCapabilitiesForTests();
      return probeEngineCapabilities();
    };
    await expect(probe()).resolves.toMatchObject({ softwareHEVC: true, threadedHEVC: false });
    vi.stubGlobal("crossOriginIsolated", true);
    await expect(probe()).resolves.toMatchObject({ threadedHEVC: true });
    vi.stubGlobal("navigator", { ...linux, hardwareConcurrency: 4 });
    await expect(probe()).resolves.toMatchObject({ softwareHEVC: true, threadedHEVC: false });
    vi.stubGlobal("navigator", linux);
    vi.stubGlobal("SharedArrayBuffer", undefined);
    await expect(probe()).resolves.toMatchObject({ softwareHEVC: true, threadedHEVC: false });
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

  it("uses a ten-bit decoder answer that arrives after the grace from the next probe on", async () => {
    vi.useFakeTimers();
    presenter.probe.mockResolvedValue(true);
    stubRuntime({ requestAdapter: async () => hardware });
    vi.stubGlobal("VideoDecoder", {
      isConfigSupported: ({ codec }: VideoDecoderConfig) =>
        new Promise((resolve) =>
          setTimeout(() => resolve({ supported: true }), codec === "av01.0.08M.10" ? 1_500 : 0),
        ),
    });
    const first = probeEngineCapabilities();
    await vi.advanceTimersByTimeAsync(HDR_CHECK_GRACE_MS);
    expect((await first)?.hdrVideoCodecs).not.toContain("av1");
    await vi.advanceTimersByTimeAsync(500);
    expect((await probeEngineCapabilities())?.hdrVideoCodecs).toContain("av1");
  });

  it("checks the extended canvas once it has worked, not for every player", async () => {
    stubRuntime({ requestAdapter: async () => hardware });
    presenter.extended.mockResolvedValueOnce(false).mockResolvedValueOnce(true);
    await expect(probeExtendedOutput()).resolves.toBe(false);
    await expect(probeExtendedOutput()).resolves.toBe(true);
    await expect(probeExtendedOutput()).resolves.toBe(true);
    expect(presenter.extended).toHaveBeenCalledTimes(2);
  });

  it("keeps an adopted engine available while the new output is still being checked", async () => {
    stubRuntime({ requestAdapter: async () => hardware });
    presenter.probe.mockResolvedValue(true);
    presenter.extended.mockReturnValue(new Promise(() => {}));
    await probeEngineCapabilities();
    const player = renderHook((high: boolean) => useBrowserEngineCapabilities(high), {
      initialProps: false,
    });
    player.rerender(true);
    expect(player.result.current.settled).toBe(false);
    expect(player.result.current.capabilities?.hdr).toBe(true);
    player.unmount();
  });

  it("never promotes a hardware adapter alone to extended canvas support", async () => {
    vi.useFakeTimers();
    stubRuntime({ requestAdapter: async () => hardware });
    presenter.extended.mockReturnValue(new Promise(() => {}));
    const extended = probeExtendedOutput();
    await vi.advanceTimersByTimeAsync(PROBE_TIMEOUT_MS);
    await expect(extended).resolves.toBe(false);
  });
});
