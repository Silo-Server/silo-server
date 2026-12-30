import { searchWords } from "./words";

/**
 * A small table of English word pieces and their meanings as vectors, built by
 * scripts/build-settings-search-vectors.py (which documents the file layout).
 * A text's vector is the average of its pieces, so "graphics card" lands near
 * "GPU" with no server or AI provider involved.
 */
export interface WordVectors {
  readonly dimensions: number;
  /** Adds the unit-length vector of `text` to `out` at `offset`; false when it knows no word of it. */
  embed(text: string, out: Float32Array, offset: number): boolean;
}

const HEADER_BYTES = 20;
const MAGIC = 0x31565753; // "SWV1"

export function parseWordVectors(buffer: ArrayBuffer): WordVectors {
  const header = new DataView(buffer, 0, HEADER_BYTES);
  if (header.getUint32(0, true) !== MAGIC) throw new Error("Not a settings search vector file");
  const count = header.getUint32(4, true);
  const dimensions = header.getUint32(8, true);
  const vocabularyBytes = header.getUint32(12, true);
  const scaleUnit = header.getFloat32(16, true);
  const scales = new Uint16Array(buffer, HEADER_BYTES, count);
  const rowBytes = dimensions / 2;
  const rows = new Uint8Array(buffer, HEADER_BYTES + count * 2, count * rowBytes);
  const pieces = new Map(
    new TextDecoder()
      .decode(new Uint8Array(buffer, HEADER_BYTES + count * (2 + rowBytes), vocabularyBytes))
      .split("\n")
      .map((piece, index) => [piece, index]),
  );

  const longestPiece = Math.max(...Array.from(pieces.keys(), (piece) => piece.length));

  function addPiece(piece: number, out: Float32Array, offset: number) {
    const scale = scales[piece]! * scaleUnit;
    const start = piece * rowBytes;
    for (let i = 0; i < rowBytes; i += 1) {
      const packed = rows[start + i]!;
      out[offset + i * 2]! += ((packed & 15) - 8) * scale;
      out[offset + i * 2 + 1]! += ((packed >> 4) - 8) * scale;
    }
  }

  /** Splits a word into the longest known pieces, or none when a part is unknown (WordPiece). */
  function wordPieces(word: string): number[] {
    const found: number[] = [];
    let start = 0;
    while (start < word.length) {
      let end = Math.min(word.length, start + longestPiece);
      let piece: number | undefined;
      for (; end > start; end -= 1) {
        piece = pieces.get((start > 0 ? "##" : "") + word.slice(start, end));
        if (piece !== undefined) break;
      }
      if (piece === undefined) return [];
      found.push(piece);
      start = end;
    }
    return found;
  }

  return {
    dimensions,
    embed(text, out, offset) {
      for (const word of searchWords(text)) {
        for (const piece of wordPieces(word)) addPiece(piece, out, offset);
      }
      let length = 0;
      for (let i = 0; i < dimensions; i += 1) length += out[offset + i]! ** 2;
      if (length === 0) return false;
      const scale = 1 / Math.sqrt(length);
      for (let i = 0; i < dimensions; i += 1) out[offset + i]! *= scale;
      return true;
    },
  };
}
