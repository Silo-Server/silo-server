import { renderHook } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  probeEngineCapabilities,
  probeExtendedOutput,
  resetEngineCapabilitiesForTests,
} from "../engine/capabilities";
import * as renderers from "../engine/renderers";
import { setBrowserDecodingEnabled } from "../engine/settings";
import { useBrowserEngineCapabilities } from "./useBrowserEngine";

function stubRuntime() {
  vi.stubGlobal("isSecureContext", true);
  vi.stubGlobal("Worker", class {});
  vi.stubGlobal("EncodedVideoChunk", class {});
  vi.stubGlobal("AudioContext", class {});
  vi.stubGlobal("AudioWorkletNode", class {});
  vi.stubGlobal("VideoDecoder", { isConfigSupported: async () => ({ supported: true }) });
  vi.stubGlobal("navigator", {
    ...navigator,
    gpu: {
      requestAdapter: async () => ({ info: { isFallbackAdapter: false } }),
    },
  });
}

describe("useBrowserEngineCapabilities", () => {
  afterEach(() => {
    resetEngineCapabilitiesForTests();
    setBrowserDecodingEnabled(true);
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it("settles synchronously on first render on an HDR display once prewarmed", async () => {
    stubRuntime();
    const probePresenter = vi.spyOn(renderers, "probePresenter").mockResolvedValue(true);
    const probeExtendedCanvas = vi.spyOn(renderers, "probeExtendedCanvas").mockResolvedValue(true);
    const [caps, extended] = await Promise.all([probeEngineCapabilities(), probeExtendedOutput()]);
    expect(caps?.hdr).toBe(true);
    expect(extended).toBe(true);
    expect(probePresenter).toHaveBeenCalledTimes(1);

    const { result } = renderHook(() => useBrowserEngineCapabilities(true));
    expect(result.current.settled).toBe(true);
    expect(result.current.capabilities?.hdr).toBe(true);
    expect(result.current.capabilities?.hdrOutput).toBe(true);
    expect(probeExtendedCanvas).toHaveBeenCalledTimes(1);
  });
});
