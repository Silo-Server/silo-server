import { beforeEach, describe, expect, it, vi } from "vitest";

import { requiredETag, withETag } from "./etag";

const request = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/request", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request")),
  v2: request,
}));

function answer(body: unknown, etag?: string) {
  request.mockImplementationOnce(async (_operation, options) => {
    options.onResponse(new Response(null, { headers: etag ? { ETag: etag } : {} }));
    return body;
  });
}

beforeEach(() => request.mockReset());

describe("requiredETag", () => {
  it.each([undefined, "*"])("refuses %j", (etag) => {
    expect(() => requiredETag(etag)).toThrow("version is unavailable");
  });
});

describe("withETag", () => {
  it("throws when the response has no ETag", async () => {
    answer({ id: "c1" });
    await expect(withETag("GET /api/v2/collections/{id}", { path: { id: "c1" } })).rejects.toThrow(
      "version is unavailable",
    );
  });
});
