import { describe, expect, it } from "vitest";

import { folderWatchResult } from "./watchResult";

const folder = (path: string, state: string, filesystem = "") => ({
  path,
  failed: false,
  check: { state, filesystem, outside_changes_missed: filesystem === "FUSE" },
});

// Setup says "Silo can watch these folders" on this answer alone.
describe("whether a library's folders can be watched", () => {
  it("names the folder that can't, however many can", () => {
    const local = folder("/local", "monitoring");
    const pool = folder("/pool", "monitoring", "FUSE");
    const share = folder("/share", "unsupported_filesystem", "NFS");
    expect(folderWatchResult([local, pool, share])).toEqual({
      state: "network",
      path: "/share",
      filesystem: "NFS",
    });
    expect(folderWatchResult([local, pool])).toMatchObject({ state: "unsure", path: "/pool" });
    expect(folderWatchResult([local])).toEqual({ state: "ready", path: "/local" });
    // A state a newer server adds.
    expect(folderWatchResult([folder("/new", "something_else")])).toMatchObject({
      state: "failed",
    });
  });

  it("claims nothing before every folder answered, or when a check didn't run", () => {
    const local = folder("/local", "monitoring");
    expect(folderWatchResult([local, { path: "/b", failed: false }]).state).toBe("checking");
    expect(folderWatchResult([local, { path: "/b", failed: true }]).state).toBe("unknown");
    expect(folderWatchResult([]).state).toBe("none");
  });
});
