import { useCallback, useSyncExternalStore } from "react";

import { imageIdentity } from "@/hooks/useImageLoaded";
import { knownLogoPalette, onLogoPalette, type LogoPalette } from "@/lib/tv/channelLogo";

const NOTHING = () => () => {};

/**
 * What is known of a logo's palette, once a tile on the page has loaded it.
 * Nothing is read here: the tile that draws the logo reads it, once. The
 * caller hears of this logo alone, and of none when it passes no address.
 */
export function useLogoPalette(url: string | null | undefined): LogoPalette | undefined {
  const identity = url ? imageIdentity(url) : "";
  const subscribe = useCallback(
    (listener: () => void) => (identity ? onLogoPalette(identity, listener) : NOTHING()),
    [identity],
  );
  return useSyncExternalStore(
    subscribe,
    () => (identity ? knownLogoPalette(identity) : undefined),
    () => undefined,
  );
}
