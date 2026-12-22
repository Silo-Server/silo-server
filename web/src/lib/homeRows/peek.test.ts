import { expect, it } from "vitest";
import type { ResolvedSection } from "@/api/types";
import { homeRow } from "./homeRow.test-support";
import { profilePeekSeed } from "./peek";

it("seeds a peek from Home's cache only while that cache is current", () => {
  const row = homeRow();
  const section = {
    section_type: row.sectionType,
    item_limit: row.itemLimit,
    items: [{ content_id: "left-out", title: "Left out" }],
  } as unknown as ResolvedSection;
  const cached = { data: { section }, dataUpdatedAt: 1, isInvalidated: false };
  expect(profilePeekSeed(cached, row, undefined)).toMatchObject([{ id: "left-out" }]);
  expect(profilePeekSeed({ ...cached, isInvalidated: true }, row, undefined)).toBeUndefined();
});
