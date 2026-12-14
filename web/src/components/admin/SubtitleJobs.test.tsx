// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, renderHook, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import { useAdminSubtitleJobs } from "@/hooks/queries/admin/subtitleJobs";
import {
  installPolicyStorageMocks,
  jsonResponse,
  renderWithPolicyProviders,
} from "@/pages/admin-policy/policyTestUtils";
import { SubtitleJobs } from "./SubtitleJobs";

beforeEach(() => {
  installPolicyStorageMocks();
  setAccessToken("fixture");
  setProfileId("owner");
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const job = {
  id: "1",
  media_file_id: "42",
  title: "Blue Orbit",
  kind: "transcribe",
  language: "fr",
  requester: "Sam",
  status: "running",
  updated_at: "2026-12-14T12:00:00Z",
  progress: 0.2,
};

it("shows new subtitle kinds and outcomes without offering cancellation", async () => {
  vi.stubGlobal("fetch", async (url: string) => {
    if (url.endsWith("/capabilities"))
      return jsonResponse({ state: "available", available: true, allowed: true });
    if (url.includes("/history"))
      return jsonResponse({
        recent: [{ ...job, kind: "proofread", status: "cancelled" }],
        languages: [],
        completed: 0,
        failed: 0,
      });
    return jsonResponse({ items: [], total: 0, page: { has_more: false } });
  });
  renderWithPolicyProviders(<SubtitleJobs />);
  expect(await screen.findByText("cancelled")).toBeInTheDocument();
  expect(screen.getByText(/proofread/)).toBeInTheDocument();
  expect(screen.queryByRole("button")).toBeNull();
});

it("withdraws cached activity when the subtitle capability state becomes unknown", async () => {
  let state = "available";
  vi.stubGlobal("fetch", async (url: string) =>
    url.endsWith("/capabilities")
      ? jsonResponse({ state, available: true, allowed: true })
      : jsonResponse({ items: [job], total: 1, page: { has_more: false } }),
  );
  const client = new QueryClient();
  const { result } = renderHook(() => useAdminSubtitleJobs(), {
    wrapper: ({ children }) => (
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    ),
  });
  await waitFor(() => expect(result.current.total).toBe(1));
  state = "degraded";
  await act(async () => {
    await client.invalidateQueries({
      predicate: (query) => query.queryKey.includes("capabilities"),
    });
  });
  await waitFor(() => expect(result.current.available).toBe(false));
  expect(result.current.total).toBe(0);
  expect(result.current.jobs).toEqual([]);
});
