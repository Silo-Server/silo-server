// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, renderHook, screen, waitFor } from "@testing-library/react";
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

it("only reads history while the jobs section is expanded", async () => {
  let historyReads = 0;
  vi.stubGlobal("fetch", async (url: string) => {
    if (url.endsWith("/capabilities"))
      return jsonResponse({ state: "available", available: true, allowed: true });
    if (url.includes("/history")) {
      historyReads++;
      return jsonResponse({ recent: [], languages: [], completed: 0, failed: 0 });
    }
    return jsonResponse({ items: [job], total: 1, page: { has_more: false } });
  });
  const { client } = renderWithPolicyProviders(<SubtitleJobs />, ["/admin/insights"]);
  const toggle = await screen.findByRole("button", { name: /AI subtitle jobs.*1/i });
  expect(historyReads).toBe(0);
  fireEvent.click(toggle);
  await screen.findByText("No completed or failed jobs in this period.");
  expect(historyReads).toBe(1);
  fireEvent.click(toggle);
  await act(async () => {
    await client.invalidateQueries({ predicate: (query) => query.queryKey.includes("history") });
  });
  expect(historyReads).toBe(1);
  expect(screen.queryByText(job.title)).toBeNull();
});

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
  renderWithPolicyProviders(<SubtitleJobs />, ["/admin/insights?view=subtitle-jobs"]);
  expect(await screen.findByText("cancelled")).toBeInTheDocument();
  expect(screen.getByText(/proofread/)).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: /cancel/i })).toBeNull();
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
  const { result, rerender } = renderHook(() => useAdminSubtitleJobs(), {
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

it.each(["active", "history"])(
  "hides both subtitle lists when %s access is denied",
  async (resource) => {
    let status = 200;
    vi.stubGlobal("fetch", async (url: string) => {
      if (url.endsWith("/capabilities"))
        return jsonResponse({ state: "available", available: true, allowed: true });
      const history = url.includes("/history");
      if (status !== 200 && history === (resource === "history"))
        return jsonResponse({ type: "error", title: "Unavailable", status }, status);
      return history
        ? jsonResponse({
            recent: [{ ...job, id: "2", title: "Amber Fields", status: "completed" }],
            languages: [],
            completed: 1,
            failed: 0,
          })
        : jsonResponse({ items: [job], total: 1, page: { has_more: false } });
    });
    const { client } = renderWithPolicyProviders(<SubtitleJobs />, [
      "/admin/insights?view=subtitle-jobs",
    ]);
    async function refresh(code: number) {
      status = code;
      await act(async () => {
        await client.invalidateQueries({ predicate: (query) => query.queryKey.includes(resource) });
      });
    }

    await screen.findByText("Amber Fields");
    await refresh(503);
    await screen.findByRole("alert");
    expect(screen.getByText(job.title)).toBeInTheDocument();
    expect(screen.getByText("Amber Fields")).toBeInTheDocument();

    await refresh(403);
    await waitFor(() => expect(screen.queryByText(job.title)).toBeNull());
    expect(screen.queryByText("Amber Fields")).toBeNull();
    expect(screen.queryByRole("button", { name: /cancel/i })).toBeNull();
  },
);

it("reloads the queue and history when the server restores monitoring", async () => {
  let allowed = true;
  let requester = "Sam";
  vi.stubGlobal("fetch", async (url: string) => {
    if (url.endsWith("/capabilities"))
      return jsonResponse({ state: "available", available: true, allowed });
    if (url.includes("/history"))
      return jsonResponse({
        recent: [{ ...job, id: "2", requester, status: "completed" }],
        languages: [],
        completed: 1,
        failed: 0,
      });
    return jsonResponse({ items: [{ ...job, requester }], total: 1, page: { has_more: false } });
  });
  const { client } = renderWithPolicyProviders(<SubtitleJobs />, [
    "/admin/insights?view=subtitle-jobs",
  ]);
  async function setAllowed(value: boolean) {
    allowed = value;
    await act(async () => {
      await client.invalidateQueries({
        predicate: (query) => query.queryKey.includes("capabilities"),
      });
    });
  }

  await waitFor(() => expect(screen.getAllByText(/Requested by Sam/)).toHaveLength(2));
  await setAllowed(false);
  await screen.findByRole("alert");
  requester = "Kari";
  await setAllowed(true);
  await waitFor(() => expect(screen.getAllByText(/Requested by Kari/)).toHaveLength(2));
});
