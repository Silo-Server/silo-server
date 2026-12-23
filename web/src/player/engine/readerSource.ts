import { CustomSource } from "mediabunny";
import type { RangeReader } from "./rangeReader";

/**
 * Opens `reader` and, when the server serves ranges, returns the source Mediabunny reads it
 * through: its public `CustomSource`, with Mediabunny's cache off and no prefetch, so each read
 * asks the reader for exactly the bytes it needs and the reader's store is the only cache.
 * Resolves null when the server ignores `Range`; the reader has then disposed itself, and the
 * caller reads with Mediabunny's stock `UrlSource`. Rejects when the open does.
 */
export async function openReaderSource(reader: RangeReader): Promise<CustomSource | null> {
  const opened = await reader.open();
  if (opened.mode !== "ranged") return null;
  return new CustomSource({
    getSize: () => opened.size,
    read: (start, end) => reader.read(start, end),
    dispose: () => reader.dispose(),
    prefetchProfile: "none",
    maxCacheSize: 0,
  });
}
