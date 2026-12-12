// @vitest-environment jsdom
import { historyImportKeys } from "./keys";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, renderHook } from "@testing-library/react";
import { createElement, type ReactNode } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { isCapturedProfileAuthorityActive } from "@/api/client";
import { v2 } from "@/api/v2/request";
import {
  useCreateHistoryImportRun,
  useHistoryImportRun,
  useHistoryImportRuns,
} from "./history-import";

vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));
vi.mock("@/api/client", async (original) => ({
  ...(await original<typeof import("@/api/client")>()),
  captureProfileRequestContext: () => ({
    accessToken: "test",
    authContextVersion: 1,
    serverOrigin: "",
    profileId: "owner",
    profileToken: null,
  }),
  isCapturedProfileAuthorityActive: vi.fn(() => true),
}));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

function wrapper(
  client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: 3 } },
  }),
) {
  return ({ children }: { children: ReactNode }) =>
    createElement(QueryClientProvider, { client }, children);
}

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.clearAllMocks();
});

describe("durable personal import monitor", () => {
  it("shows a worker requeue on the next monitor read", async () => {
    const client = new QueryClient();
    const key = [...historyImportKeys.run("run"), ":1:owner"];
    client.setQueryData(key, { id: "run", status: "running", fetched: 25 });
    vi.mocked(v2).mockResolvedValueOnce({ id: "run", status: "queued", fetched: 25 } as never);
    renderHook(() => useHistoryImportRun("run"), { wrapper: wrapper(client) });
    await act(async () => {});
    expect(client.getQueryData(key)).toMatchObject({ status: "queued" });
  });

  it("keeps a realtime completion when an earlier poll resolves", async () => {
    const client = new QueryClient();
    const key = [...historyImportKeys.run("run"), ":1:owner"];
    vi.mocked(v2).mockImplementationOnce(async () => {
      client.setQueryData(key, { id: "run", status: "completed", terminal: true });
      return { id: "run", status: "running", terminal: false } as never;
    });
    renderHook(() => useHistoryImportRun("run"), { wrapper: wrapper(client) });
    await act(async () => {});
    expect(client.getQueryData(key)).toMatchObject({ status: "completed" });
  });

  it.each([
    [25, "history_created"],
    [50, "history_created"],
    [50, "favorites_imported"],
    [50, "ratings_imported"],
  ] as const)(
    "keeps newer counts when a list read with %i fetched and fewer %s finishes late",
    async (fetched, counter) => {
      const client = new QueryClient();
      const key = [...historyImportKeys.runs(), ":1:owner"];
      vi.mocked(v2).mockImplementationOnce(async () => {
        client.setQueryData(key, [{ id: "run", status: "running", fetched: 50, [counter]: 60 }]);
        return { items: [{ id: "run", status: "running", fetched, [counter]: 40 }] } as never;
      });
      renderHook(() => useHistoryImportRuns(), { wrapper: wrapper(client) });
      await act(async () => {});
      expect(client.getQueryData(key)).toMatchObject([{ fetched: 50, [counter]: 60 }]);
    },
  );

  it("honors polling interval and stops after terminal cancellation", async () => {
    vi.useFakeTimers();
    let reads = 0;
    vi.mocked(v2).mockImplementation((_op, options) => {
      (options as { onResponse?: (r: Response) => void }).onResponse?.(
        new Response(null, {
          headers: { "Retry-After": "2", Location: "/api/v2/history-imports/runs/run" },
        }),
      );
      return Promise.resolve({
        id: "run",
        user_id: "1",
        status: ++reads === 1 ? "canceling" : "cancelled",
        terminal: reads > 1,
        cancelable: false,
      }) as never;
    });
    renderHook(() => useHistoryImportRun("run"), { wrapper: wrapper() });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1);
    });
    expect(reads).toBe(1);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1998);
    });
    expect(reads).toBe(1);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(2);
    });
    expect(reads).toBe(2);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10000);
    });
    expect(reads).toBe(2);
  });
  it("keeps a realtime completion when the start response arrives late", async () => {
    const client = new QueryClient();
    const key = [...historyImportKeys.run("run"), ":1:owner"];
    const location = "/api/v2/history-imports/runs/run";
    vi.mocked(v2).mockImplementationOnce(async (_op, options) => {
      client.setQueryData(key, { id: "run", status: "completed", terminal: true, fetched: 50 });
      (options as { onResponse?: (r: Response) => void }).onResponse?.(
        new Response(null, { headers: { Location: location } }),
      );
      return { id: "run", status: "queued", terminal: false, fetched: 0 } as never;
    });
    const { result } = renderHook(() => useCreateHistoryImportRun(), { wrapper: wrapper(client) });
    await act(async () => {
      await result.current.mutateAsync({ profile_id: "owner", source: "plex" });
    });
    expect(client.getQueryData(key)).toMatchObject({
      status: "completed",
      terminal: true,
      fetched: 50,
      location,
    });
  });

  it("does not retry uncertain acceptance despite mutation retry defaults", async () => {
    vi.mocked(v2).mockRejectedValue(
      new Error("Acceptance could not be confirmed; check imports before submitting again"),
    );
    const { result } = renderHook(() => useCreateHistoryImportRun(), { wrapper: wrapper() });
    await act(async () => {
      await expect(result.current.mutateAsync({ profile_id: "p", source: "plex" })).rejects.toThrow(
        "acceptance could not be confirmed",
      );
    });
    expect(v2).toHaveBeenCalledTimes(1);
  });
  it("refuses an unexpected accepted Location without resubmitting", async () => {
    vi.mocked(v2).mockImplementation((_op, options) => {
      (options as { onResponse?: (r: Response) => void }).onResponse?.(
        new Response(null, { headers: { Location: "https://unexpected.invalid/run" } }),
      );
      return Promise.resolve({
        id: "run",
        user_id: "1",
        status: "queued",
        terminal: false,
        cancelable: false,
      }) as never;
    });
    const { result } = renderHook(() => useCreateHistoryImportRun(), { wrapper: wrapper() });
    await act(async () => {
      await expect(result.current.mutateAsync({ profile_id: "p", source: "plex" })).rejects.toThrow(
        "Refresh imports",
      );
    });
    expect(v2).toHaveBeenCalledTimes(1);
  });
  it("stops failed polling until an explicit refresh", async () => {
    vi.useFakeTimers();
    vi.mocked(v2).mockRejectedValue(new Error("unavailable"));
    const { result } = renderHook(() => useHistoryImportRun("run"), { wrapper: wrapper() });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10000);
    });
    expect(v2).toHaveBeenCalledTimes(1);
    await act(async () => {
      await result.current.refetch();
    });
    expect(v2).toHaveBeenCalledTimes(2);
  });
});

it("does not publish an accepted run after profile authority is lost", async () => {
  vi.mocked(v2).mockImplementationOnce((_op, options) => {
    (options as { onResponse?: (r: Response) => void }).onResponse?.(
      new Response(null, { headers: { Location: "/api/v2/history-imports/runs/run" } }),
    );
    vi.mocked(isCapturedProfileAuthorityActive).mockReturnValueOnce(false);
    return Promise.resolve({
      id: "run",
      user_id: "1",
      status: "queued",
      terminal: false,
      cancelable: false,
    }) as never;
  });
  const { result } = renderHook(() => useCreateHistoryImportRun(), { wrapper: wrapper() });
  await act(async () => {
    await expect(result.current.mutateAsync({ profile_id: "p", source: "plex" })).rejects.toThrow();
  });
  expect(result.current.data).toBeUndefined();
  expect(v2).toHaveBeenCalledTimes(1);
});
