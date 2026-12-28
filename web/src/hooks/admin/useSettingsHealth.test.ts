import { expect, it } from "vitest";

import type { CatalogSearchStatus } from "@/hooks/queries/admin/settings";

import { buildSettingsHealth } from "./useSettingsHealth";

it("asks the admin to fix Meilisearch that has no URL", () => {
  const reason = "Silo started without a Meilisearch URL; using Postgres search";
  const search = {
    active_provider: "postgres",
    degraded: true,
    degraded_reason: reason,
    meilisearch: { configured: false, healthy: false },
  } as CatalogSearchStatus;
  const items = buildSettingsHealth({
    settings: { "catalog.search.provider": "meilisearch" },
    search,
  });
  expect(items.find((item) => item.id === "search")).toMatchObject({
    state: "warn",
    detail: reason,
    action: { page: "search" },
  });
});
