import { afterEach, describe, expect, it, vi } from "vitest";

const SAMPLE_KEY = "DELETE /api/v2/account/identities/{id}" as const;

describe("operationsLoader", () => {
  afterEach(() => {
    vi.doUnmock("./operations");
    vi.resetModules();
  });

  it("falls back to the route key synchronously until resolveV2OperationId lazily loads the table", async () => {
    vi.resetModules();
    const loader = await import("./operationsLoader");

    expect(loader.cachedV2OperationId(SAMPLE_KEY)).toBeNull();
    expect(loader.syncV2OperationId(SAMPLE_KEY)).toBe(SAMPLE_KEY);

    await expect(loader.resolveV2OperationId(SAMPLE_KEY)).resolves.toBe("deleteAccountIdentity");
    expect(loader.cachedV2OperationId(SAMPLE_KEY)).toBe("deleteAccountIdentity");
    expect(loader.syncV2OperationId(SAMPLE_KEY)).toBe("deleteAccountIdentity");
  });

  it("returns the route key when chunk loading fails and recovers on a later retry", async () => {
    vi.resetModules();
    vi.doMock("./operations", () => {
      throw new Error("chunk 404");
    });
    const loader = await import("./operationsLoader");

    await expect(loader.resolveV2OperationId(SAMPLE_KEY)).resolves.toBe(SAMPLE_KEY);
    expect(loader.cachedV2OperationId(SAMPLE_KEY)).toBeNull();
    expect(loader.syncV2OperationId(SAMPLE_KEY)).toBe(SAMPLE_KEY);

    // Once the chunk becomes available again, the cleared in-flight promise retries cleanly.
    vi.doUnmock("./operations");
    await expect(loader.resolveV2OperationId(SAMPLE_KEY)).resolves.toBe("deleteAccountIdentity");
    expect(loader.cachedV2OperationId(SAMPLE_KEY)).toBe("deleteAccountIdentity");
  });
});
