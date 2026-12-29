/**
 * Holds media segments on disk for one playback transport.
 *
 * IndexedDB rather than the origin private file system: that one needs a
 * secure context, and many Silo servers are reached over plain HTTP on a LAN.
 * Segments are stored as ArrayBuffers because Chromium can refuse large Blobs.
 *
 * Each transport has a database of its own, deleted as a whole when it ends.
 */
const DB_PREFIX = "silo-disk-buffer-";
const SEGMENTS = "segments";
/** The databases this page has open. */
const openHere = new Set<string>();

export interface SegmentStore {
  put(key: string, data: ArrayBuffer): Promise<void>;
  get(key: string): Promise<ArrayBuffer | undefined>;
  delete(keys: string[]): Promise<void>;
  /** Closes the store and deletes everything in it. */
  destroy(): void;
}

function settled(tx: IDBTransaction): Promise<void> {
  return new Promise((resolve, reject) => {
    tx.oncomplete = () => resolve();
    tx.onabort = () => reject(tx.error ?? new Error("The transaction was aborted"));
  });
}

/**
 * Deletes what a closed or crashed tab left behind. A database another tab
 * still plays from stays intact: its open connection ignores `versionchange`,
 * so the browser holds the deletion until that tab closes it.
 */
export async function deleteAbandonedStores(): Promise<void> {
  try {
    for (const { name } of await indexedDB.databases()) {
      if (name?.startsWith(DB_PREFIX) && !openHere.has(name)) indexedDB.deleteDatabase(name);
    }
  } catch {
    // No IndexedDB here, so nothing was left in it.
  }
}

export async function openSegmentStore(): Promise<SegmentStore> {
  // crypto.randomUUID is missing outside secure contexts.
  const name = `${DB_PREFIX}${Date.now()}-${Math.random().toString(36).slice(2)}`;
  openHere.add(name);
  const db = await new Promise<IDBDatabase>((resolve, reject) => {
    const request = indexedDB.open(name, 1);
    request.onupgradeneeded = () => request.result.createObjectStore(SEGMENTS);
    request.onsuccess = () => resolve(request.result);
    request.onerror = () => reject(request.error);
  });
  void deleteAbandonedStores();
  return {
    async put(key, data) {
      const tx = db.transaction(SEGMENTS, "readwrite");
      const done = settled(tx);
      tx.objectStore(SEGMENTS).put(data, key);
      await done;
    },
    async get(key) {
      const tx = db.transaction(SEGMENTS, "readonly");
      const done = settled(tx);
      const request = tx.objectStore(SEGMENTS).get(key);
      await done;
      return request.result as ArrayBuffer | undefined;
    },
    async delete(keys) {
      const tx = db.transaction(SEGMENTS, "readwrite");
      const done = settled(tx);
      for (const key of keys) tx.objectStore(SEGMENTS).delete(key);
      await done;
    },
    destroy() {
      db.close();
      openHere.delete(name);
      indexedDB.deleteDatabase(name);
    },
  };
}
