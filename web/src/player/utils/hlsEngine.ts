import type HlsType from "hls.js";
import type { LevelDetails, MediaFragment } from "hls.js";

// A synthetic VOD playlist may end with empty segments. hls.js deliberately
// ignores gaps for end-of-stream, so move its end marker to the last media
// segment FFmpeg actually produced. The controller still checks the buffered
// ranges and handles seeks, eviction and MediaSource completion itself.
// onEndKnown runs once the server has said where the media ends.
export function transcodeStreamController(Hls: typeof HlsType, onEndKnown?: () => void) {
  const Controller = Hls.DefaultConfig.streamController;
  return class extends Controller {
    private lastSegment?: MediaFragment;

    constructor(...args: ConstructorParameters<typeof Controller>) {
      super(...args);
      const [hls, tracker] = args;
      hls.on(Hls.Events.FRAG_LOADED, (_, { frag, networkDetails }) => {
        if (frag.type !== "main" || typeof frag.sn !== "number" || !networkDetails) return;
        const header = "X-Silo-Last-Segment";
        const value =
          "getResponseHeader" in networkDetails
            ? networkDetails.getResponseHeader(header)
            : networkDetails.headers.get(header);
        if (!value) return;
        const details = hls.latestLevelDetails;
        if (!details || details.live || details.fragments[frag.sn - details.startSN] !== frag)
          return;
        const last = details.fragments[Number(value) - details.startSN];
        if (!last || String(last.sn) !== value || last.sn >= frag.sn || last.gap) return;

        // Removing a gap marked endList would clear the tracker's new end.
        frag.endList = false;
        last.endList = true;
        this.lastSegment = last;
        onEndKnown?.();
        const state = tracker.getState(last);
        if (state === "OK" || state === "PARTIAL") tracker.fragBuffered(last);
      });
    }

    protected override getNextFragment(position: number, details: LevelDetails) {
      const next = super.getNextFragment(position, details);
      const last = this.lastSegment;
      if (!last || details.fragments[last.sn - details.startSN] !== last) return next;
      // A backward seek clears tracked gaps. Don't fetch the empty tail
      // again while the player is filling a hole earlier in this playlist.
      // After a seek into that tail hls.js has nothing to load, but the stream
      // only ends once the last segment with media is buffered.
      if (next ? next.sn > last.sn : position >= last.start) {
        return this.fragmentTracker.getState(last) === "NOT_LOADED" ? last : null;
      }
      return next;
    }
  };
}

export type HLSEngineV3 = "native" | "hlsjs" | "unsupported";

interface HLSJSSupportV3 {
  isSupported(): boolean;
}

export type ResolvedHLSEngineV3<T extends HLSJSSupportV3> =
  | { engine: "native" | "unsupported" }
  | { engine: "hlsjs"; hlsjs: T };

export function isSafariBrowserV3(userAgent: string): boolean {
  return (
    /Safari\//i.test(userAgent) &&
    !/(?:Chrome|Chromium|CriOS|Edg|EdgiOS|OPR|OPiOS|Firefox|FxiOS)\//i.test(userAgent)
  );
}

function nativeHLSPreferred(nativeSupported: boolean, preferNativeHLS: boolean): boolean {
  return preferNativeHLS && nativeSupported;
}

export function selectHLSEngineV3(
  _dynamicRange: string | undefined,
  nativeSupported: boolean,
  hlsJSSupported: boolean,
  preferNativeHLS = false,
): HLSEngineV3 {
  if (nativeHLSPreferred(nativeSupported, preferNativeHLS)) return "native";
  if (hlsJSSupported) return "hlsjs";
  if (nativeSupported) return "native";
  return "unsupported";
}

export async function resolveHLSEngineV3<T extends HLSJSSupportV3>(
  dynamicRange: string | undefined,
  nativeSupported: boolean,
  loadHLSJS: () => Promise<T>,
  onHLSJSUnavailable?: (error: unknown) => void,
  preferNativeHLS = false,
): Promise<ResolvedHLSEngineV3<T>> {
  if (nativeHLSPreferred(nativeSupported, preferNativeHLS)) {
    return { engine: "native" };
  }

  try {
    const hlsjs = await loadHLSJS();
    const engine = selectHLSEngineV3(
      dynamicRange,
      nativeSupported,
      hlsjs.isSupported(),
      preferNativeHLS,
    );
    return engine === "hlsjs" ? { engine, hlsjs } : { engine };
  } catch (error) {
    if (nativeSupported) {
      // Falling back to the media element keeps playback alive, but the
      // preferred engine's loss (and its tuned retry/recovery behavior) must
      // not be silent — hand the cause to the caller before degrading.
      onHLSJSUnavailable?.(error);
      return { engine: "native" };
    }
    throw error;
  }
}
