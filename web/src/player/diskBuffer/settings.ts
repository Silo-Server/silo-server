import { storage } from "@/utils/storage";
import { isSafariBrowserV3 } from "../utils/hlsEngine";

const MIB = 2 ** 20;
const GIB = 2 ** 30;

/** The sizes offered, in bytes; 0 keeps the browser's own memory buffer only. */
export const DISK_BUFFER_CHOICES = [0, 500 * MIB, 2 * GIB, 5 * GIB, 10 * GIB] as const;

/**
 * Safari plays HLS in its media element, which fetches segments by itself. A
 * browser that cannot list its databases could not find what a closed tab left.
 */
export function diskBufferSupported(): boolean {
  return (
    typeof globalThis.indexedDB?.databases === "function" && !isSafariBrowserV3(navigator.userAgent)
  );
}

/**
 * How much disk this browser may use to buffer the video being watched. The
 * choice stays in this browser: free disk space belongs to the device, not to
 * the profile. Off unless the viewer turned it on.
 */
export function diskBufferLimitBytes(): number {
  if (!diskBufferSupported()) return 0;
  const stored = Number(storage.get(storage.KEYS.DISK_BUFFER_BYTES));
  return DISK_BUFFER_CHOICES.find((choice) => choice === stored) ?? 0;
}

export function setDiskBufferLimitBytes(bytes: number): void {
  storage.set(storage.KEYS.DISK_BUFFER_BYTES, String(bytes));
}
