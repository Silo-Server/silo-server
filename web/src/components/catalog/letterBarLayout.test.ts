import { describe, expect, it } from "vitest";

import { letterBarColumns } from "./letterBarLayout";

describe("letterBarColumns", () => {
  it.each([
    // Default 16px text: the rail wraps below 600px of window, as before.
    { viewportHeight: 600, rootFontSize: 16, bannerHeight: 0, columns: 1 },
    { viewportHeight: 599, rootFontSize: 16, bannerHeight: 0, columns: 2 },
    // A 24px browser default with Extra large (30px root) at 650px tall
    // (#4898): one column would leave 7.6px rows.
    { viewportHeight: 650, rootFontSize: 30, bannerHeight: 0, columns: 2 },
    // The impersonation banner takes its height off the rail.
    { viewportHeight: 620, rootFontSize: 16, bannerHeight: 40, columns: 2 },
  ])(
    "$viewportHeight px window, $rootFontSize px text, $bannerHeight px banner: $columns column(s)",
    ({ columns, ...space }) => {
      expect(letterBarColumns(space)).toBe(columns);
    },
  );
});
