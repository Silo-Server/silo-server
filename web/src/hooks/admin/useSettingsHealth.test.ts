import { createElement, type ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderHook } from "@testing-library/react";
import { expect, it, vi } from "vitest";

import type { CatalogSearchStatus } from "@/hooks/queries/admin/settings";
import { adminKeys } from "@/hooks/queries/keys";

import { useSettingsAttention } from "./useSettingsHealth";

const settings: { data: Record<string, string> } = { data: {} };

vi.mock("@/hooks/queries/admin/settings", async (importOriginal) => ({
  ...(await importOriginal<object>()),
  useAdminServerSettings: () => settings,
  useAdminSensitiveStatus: () => ({ data: { configured: [] } }),
  useAdminServerStatus: () => ({ data: { restart_required: false } }),
}));
vi.mock("@/hooks/useBranding", () => ({
  useBranding: () => ({ loaded: true, storageAvailable: true }),
}));

it("reports Meilisearch without a URL until the admin goes back to Postgres", () => {
  const reason = "Silo started without a Meilisearch URL; using Postgres search";
  const client = new QueryClient();
  client.setQueryData(adminKeys.catalogSearchStatus(), {
    active_provider: "postgres",
    degraded: true,
    degraded_reason: reason,
    meilisearch: { configured: false, healthy: false },
  } as CatalogSearchStatus);
  settings.data = { "catalog.search.provider": "meilisearch" };
  const { result, rerender } = renderHook(() => useSettingsAttention(), {
    wrapper: ({ children }: { children: ReactNode }) =>
      createElement(QueryClientProvider, { client }, children),
  });
  const search = () => result.current.find((item) => item.id === "search");
  expect(search()).toMatchObject({ state: "warn", detail: reason, action: { page: "search" } });

  // The status is no longer read then, but the last answer is still cached.
  settings.data = { "catalog.search.provider": "postgres" };
  rerender();
  expect(search()).toBeUndefined();
});
