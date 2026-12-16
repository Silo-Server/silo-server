import { beforeEach, describe, expect, it, vi } from "vitest";

import { v2 } from "@/api/v2/request";
import { v2Recorder } from "./v2Recorder";

vi.mock("@/api/v2/request", async () => (await import("./v2Recorder")).mockV2Request());

// These tests break the invariants on purpose, so they reset the recorder
// themselves instead of installing its after-test checks.
beforeEach(() => v2Recorder.reset());

describe("v2Recorder", () => {
  it("fails an operation it has no answer for and remembers it", async () => {
    await expect(v2("GET /api/v2/collections/server")).rejects.toThrow("no answer");
    expect(v2Recorder.unanswered).toEqual(["GET /api/v2/collections/server"]);
  });

  it("reports requests that break the collection wire rules", async () => {
    v2Recorder.answer("PATCH /api/v2/admin/collections/{id}", {});
    v2Recorder.answer("DELETE /api/v2/collections/{id}", undefined);
    v2Recorder.know({ id: "c1", collection_type: "manual" });
    const send = (operation: string, options: object) =>
      (v2 as unknown as (operation: string, options: object) => Promise<unknown>)(
        operation,
        options,
      ).catch(() => undefined);

    await send("DELETE /api/v2/collections/{id}", { path: { id: "c2" } });
    await send("POST /api/v2/admin/collections", {
      body: { collection_type: "manual", library_ids: [1], sort_config: {} },
    });
    await send("PATCH /api/v2/admin/collections/{id}", {
      path: { id: "c3" },
      headers: { "If-Match": v2Recorder.etag("/api/v2/admin/collections/c3") },
      body: { title: "No type" },
    });
    await send("PATCH /api/v2/collections/{id}", {
      path: { id: "c1" },
      headers: { "If-Match": v2Recorder.etag("/api/v2/collections/c1") },
      body: { query_definition: {} },
    });

    expect(v2Recorder.wireInvariantViolations()).toEqual([
      "DELETE /api/v2/collections/{id} (/api/v2/collections/c2) has no If-Match",
      "POST /api/v2/admin/collections (/api/v2/admin/collections) sends library_ids that are not strings",
      "POST /api/v2/admin/collections (/api/v2/admin/collections) sends query_definition or sort_config for a manual collection",
      "PATCH /api/v2/admin/collections/{id} (/api/v2/admin/collections/c3) does not name collection_type",
      "PATCH /api/v2/collections/{id} (/api/v2/collections/c1) sends query_definition or sort_config for a manual collection",
    ]);
  });
});
