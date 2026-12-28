import { describe, expect, it } from "vitest";

import { rowItemCount } from "./describe";

describe("how many cards a row shows", () => {
  it("counts an On Now row's channels, up to 50, and other rows' titles", () => {
    expect(rowItemCount("tv_on_now", 12)).toBe("12 channels");
    expect(rowItemCount("tv_on_now", 80)).toBe("50 channels");
    expect(rowItemCount("recently_added", 80)).toBe("80 titles");
  });
});
