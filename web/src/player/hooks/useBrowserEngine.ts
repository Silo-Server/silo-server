import { useEffect, useState } from "react";
import {
  getCachedEngineCapabilities,
  getCachedExtendedOutput,
  probeEngineCapabilities,
  probeExtendedOutput,
  type EngineCapabilities,
} from "../engine/capabilities";
import { isBrowserDecodingEnabled } from "../engine/settings";

export interface BrowserEngineState {
  /** False until the probe has answered; playback start waits for it. */
  settled: boolean;
  /** Null when browser decoding is off or this browser cannot run it. */
  capabilities: EngineCapabilities | null;
}

/**
 * The browser decode engine's capabilities for this page, when the viewer has
 * turned browser decoding on. The setting is read once per player mount, so a
 * change applies from the next playback.
 */
export function useBrowserEngineCapabilities(graphicsHDR = false): BrowserEngineState {
  const [enabled] = useState(isBrowserDecodingEnabled);
  const [state, setState] = useState(() => {
    const cached = getCachedEngineCapabilities();
    if (!cached.settled || !cached.capabilities) {
      return { ...cached, graphicsHDR: false };
    }
    const extendedWarm = graphicsHDR && cached.capabilities.hdr && getCachedExtendedOutput();
    if (!graphicsHDR || !cached.capabilities.hdr || extendedWarm) {
      return {
        settled: true,
        graphicsHDR,
        capabilities: { ...cached.capabilities, hdrOutput: extendedWarm },
      };
    }
    return { ...cached, graphicsHDR: false };
  });
  // Do not start or replan on a stale answer while moving between outputs.
  const pending =
    enabled && (!state.settled || (state.capabilities?.hdr && state.graphicsHDR !== graphicsHDR));
  useEffect(() => {
    if (!pending) return;
    let cancelled = false;
    void Promise.all([probeEngineCapabilities(), graphicsHDR ? probeExtendedOutput() : false]).then(
      ([engine, extended]) => {
        if (cancelled) return;
        setState({
          settled: true,
          graphicsHDR,
          capabilities: engine && { ...engine, hdrOutput: engine.hdr && extended },
        });
      },
    );
    return () => {
      cancelled = true;
    };
  }, [graphicsHDR, pending]);

  if (!enabled) return { settled: true, capabilities: null };
  if (pending) {
    // An earlier plan may land during this check. Keep the decoder available
    // without carrying the previous display's HDR output into the new one.
    return {
      settled: false,
      capabilities: state.capabilities && { ...state.capabilities, hdrOutput: false },
    };
  }
  return state;
}
