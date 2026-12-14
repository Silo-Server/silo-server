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

it("keeps the current page through a temporary failure but drops it when access changes", async () => {
  const grant = { state: "available", available: true, allowed: true };
  let capability = () => jsonResponse(grant);
  vi.stubGlobal("fetch", async (url: string) =>
    url.endsWith("/capabilities")
      ? capability()
      : jsonResponse({ items: [job], total: 11, page: { has_more: false } }),
  );
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const { result, rerender } = renderHook(() => useAdminSubtitleJobs("page-two"), {
    wrapper: ({ children }) => (
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    ),
  });
  async function refresh(response: () => Response) {
    capability = response;
    await act(async () => {
      await client.invalidateQueries({
        predicate: (query) => query.queryKey.includes("capabilities"),
      });
    });
  }
  const outage = () => jsonResponse({ type: "busy", title: "Busy", status: 503 }, 503);
  await waitFor(() => expect(result.current.total).toBe(11));
  await refresh(outage);
  await waitFor(() => expect(result.current.capabilityError).toBe(true));
  expect(result.current.total).toBe(11);
  expect(result.current.jobs).toEqual([job]);

  await refresh(() => jsonResponse({ type: "forbidden", title: "Forbidden", status: 403 }, 403));
  await waitFor(() => expect(result.current.available).toBe(false));
  await refresh(outage);
  rerender();
  expect(result.current.jobs).toEqual([]);
  expect(result.current.total).toBe(0);

  await refresh(() => jsonResponse(grant));
  await waitFor(() => expect(result.current.total).toBe(11));
  await refresh(() => jsonResponse({ ...grant, state: "degraded" }));
  await waitFor(() => expect(result.current.available).toBe(false));
  expect(result.current.total).toBe(0);
  expect(result.current.jobs).toEqual([]);
});
