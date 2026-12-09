import type { v2Operations } from "./operations";

export type V2OperationMapKey = keyof typeof v2Operations;

let loadedV2Operations: typeof v2Operations | null = null;
let v2OperationsPromise: Promise<typeof v2Operations> | null = null;

function loadV2Operations(): Promise<typeof v2Operations> {
  if (loadedV2Operations) return Promise.resolve(loadedV2Operations);
  v2OperationsPromise ??= import("./operations")
    .then((module) => {
      loadedV2Operations = module.v2Operations;
      return module.v2Operations;
    })
    .catch((error: unknown) => {
      v2OperationsPromise = null;
      throw error;
    });
  return v2OperationsPromise;
}

/** Returns the cached OpenAPI operation id synchronously when already loaded, else null. */
export function cachedV2OperationId<K extends V2OperationMapKey>(key: K): string | null {
  return loadedV2Operations ? loadedV2Operations[key] : null;
}

/**
 * Resolves the OpenAPI operation id synchronously when the lazy table is
 * already cached, else falls back to the `METHOD /path` key so timeout paths
 * never block on fetching a chunk from a stalled server.
 */
export function syncV2OperationId<K extends V2OperationMapKey>(key: K): string {
  return loadedV2Operations ? loadedV2Operations[key] : key;
}

/**
 * Resolves the OpenAPI operation id for `key` lazily on error paths so the
 * generated operations table (~81 KB) stays out of the launch bundle.
 */
export async function resolveV2OperationId<K extends V2OperationMapKey>(key: K): Promise<string> {
  if (loadedV2Operations) return loadedV2Operations[key];
  try {
    const operations = await loadV2Operations();
    return operations[key];
  } catch {
    return key;
  }
}

/** Preloads the operations table for tests that assert exact ids under fake timers. */
export async function loadV2OperationsForTests(): Promise<void> {
  await loadV2Operations();
}
