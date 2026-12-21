import type { EncodedPacket, EncodedPacketSink } from "mediabunny";

/** Only failures reading packets should trigger a reconnect to the same stream. */
export class PacketReadError extends Error {
  constructor(kind: "video" | "audio", error: unknown) {
    super(`Reading ${kind} failed: ${String(error)}`);
  }
}

/** A failed start lookup needs the same reconnect handling as any later packet read. */
export async function findStartPacket<T>(
  kind: "video" | "audio",
  lookup: () => Promise<T | null>,
): Promise<T | null> {
  try {
    return await lookup();
  } catch (error) {
    throw new PacketReadError(kind, error);
  }
}

/**
 * Catch only errors from next() so a decoder rejecting a packet keeps its own
 * failure classification and can fall back to another playback route.
 */
export async function* readPackets(
  kind: "video" | "audio",
  sink: EncodedPacketSink,
  start: EncodedPacket,
): AsyncGenerator<EncodedPacket> {
  const packets = sink.packets(start)[Symbol.asyncIterator]();
  try {
    while (true) {
      let next: IteratorResult<EncodedPacket>;
      try {
        next = await packets.next();
      } catch (error) {
        throw new PacketReadError(kind, error);
      }
      if (next.done) return;
      yield next.value;
    }
  } finally {
    await packets.return?.();
  }
}
