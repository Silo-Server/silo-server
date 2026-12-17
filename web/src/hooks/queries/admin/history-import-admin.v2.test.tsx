// @vitest-environment jsdom
import { adminKeys } from "../keys";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, renderHook } from "@testing-library/react";
import { type ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { v2 } from "@/api/v2/request";
import {
  useAdminBulkRun,
  useAdminHistoryImportMappings,
  useCancelAdminRun,
  useAdminHistoryImportRuns,
  useCreateAdminRunForMapping,
} from "./history-import-admin";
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
  isCapturedProfileAuthorityActive: () => true,
  isProfileRequestContextCurrent: () => true,
}));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));
function wrapper(
  client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: 3 } },
  }),
) {
  return ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={client}>{children}</QueryClientProvider>
  );
}
beforeEach(() => vi.useFakeTimers());
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.clearAllMocks();
});
it("keeps each destination paired with its own edit tag across mapping pages", async () => {
  const row = {
    source_id: "1",
    silo_user_id: "2",
    silo_profile_id: "sam",
    silo_profile_name: "Sam",
  };
  vi.mocked(v2)
    .mockResolvedValueOnce({
      items: [{ ...row, id: "3", etag: '"first"' }],
      page: { has_more: true, next_cursor: "next" },
    } as never)
    .mockResolvedValueOnce({
      items: [
        { ...row, id: "4", silo_profile_id: "lee", silo_profile_name: "Lee", etag: '"second"' },
      ],
      page: { has_more: false },
    } as never);
  const { result } = renderHook(() => useAdminHistoryImportMappings(1), { wrapper: wrapper() });
  await act(async () => {
    await vi.advanceTimersByTimeAsync(1);
  });
  expect(v2).toHaveBeenCalledTimes(2);
  expect(result.current.data).toMatchObject([
    { id: 3, silo_profile_name: "Sam", etag: '"first"' },
    { id: 4, silo_profile_name: "Lee", etag: '"second"' },
  ]);
});

describe("durable admin import runs", () => {
  it("keeps a realtime completion when the admin list poll resolves", async () => {
    const client = new QueryClient();
    const key = [...adminKeys.historyImportAdminRun("run"), ":1:owner"];
    const active = { id: "run", user_id: "1", status: "running", terminal: false };
    vi.mocked(v2)
      .mockResolvedValueOnce({ items: [active] } as never)
      .mockImplementationOnce(async () => {
        client.setQueryData(key, { id: "run", status: "completed", terminal: true });
        return active as never;
      });
    const { result } = renderHook(() => useAdminHistoryImportRuns(), { wrapper: wrapper(client) });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1);
    });
    expect(result.current.data).toMatchObject([{ status: "completed" }]);
    expect(client.getQueryData(key)).toMatchObject({ status: "completed" });
  });

  it.each(["append", "refetch"])(
    "keeps a completion while loading page two during %s",
    async (mode) => {
      const client = new QueryClient();
      const key = [...adminKeys.historyImportAdminRun("run"), ":1:owner"];
      const list = [...adminKeys.historyImportAdminRuns({}), ":1:owner"];
      const active = {
        id: "run",
        user_id: "1",
        status: "running",
        terminal: false,
        cancelable: true,
      };
      const first = { items: [active], page: { has_more: true, next_cursor: "next" } };
      const second = { items: [{ id: "older", terminal: true }] };
      vi.mocked(v2)
        .mockResolvedValueOnce(first as never)
        .mockResolvedValueOnce(active as never);
      const { result } = renderHook(() => useAdminHistoryImportRuns(), {
        wrapper: wrapper(client),
      });
      await act(async () => {
        await vi.advanceTimersByTimeAsync(1);
      });
      if (mode === "refetch") {
        vi.mocked(v2).mockResolvedValueOnce(second as never);
        await act(async () => {
          await result.current.fetchNextPage();
        });
        vi.mocked(v2)
          .mockResolvedValueOnce(first as never)
          .mockResolvedValueOnce(active as never);
      }
      vi.mocked(v2).mockImplementationOnce(async () => {
        client.setQueryData(key, {
          ...active,
          status: "completed",
          terminal: true,
          cancelable: false,
        });
        return second as never;
      });
      await act(async () => {
        if (mode === "append") await result.current.fetchNextPage();
        else await client.refetchQueries({ queryKey: list });
        await vi.advanceTimersByTimeAsync(1);
      });
      expect(result.current.data).toMatchObject([
        { status: "completed", cancelable: false },
        { id: "older" },
      ]);
    },
  );

  it("keeps a completion that arrives before a bulk start response", async () => {
    const client = new QueryClient();
    const key = [...adminKeys.historyImportAdminRun("run"), ":1:owner"];
    vi.mocked(v2).mockImplementationOnce(async () => {
      client.setQueryData(key, { id: "run", status: "completed", terminal: true });
      const run = { id: "run", user_id: "1", status: "running", terminal: false };
      return { outcomes: [{ mapping_id: "2", run }] } as never;
    });
    const { result } = renderHook(() => useAdminBulkRun(), { wrapper: wrapper(client) });
    await act(async () => {
      await result.current.mutateAsync({ id: 2, mappingEtags: ['"first"', '"second"'] });
    });
    expect(client.getQueryData(key)).toMatchObject({ status: "completed" });
    expect(vi.mocked(v2).mock.calls[0]?.[1]?.body).toEqual({
      mapping_etags: ['"first"', '"second"'],
    });
  });

  it("keeps a completion that arrives before the cancel response", async () => {
    const client = new QueryClient();
    const key = [...adminKeys.historyImportAdminRun("run"), ":1:owner"];
    vi.mocked(v2).mockImplementationOnce(async () => {
      client.setQueryData(key, { id: "run", status: "completed", terminal: true });
      return { id: "run", status: "canceling", terminal: false } as never;
    });
    const { result } = renderHook(() => useCancelAdminRun(), { wrapper: wrapper(client) });
    await act(async () => {
      await result.current.mutateAsync("run");
    });
    expect(client.getQueryData(key)).toMatchObject({ status: "completed" });
  });

  it("never retries an ambiguous start despite client mutation retry defaults", async () => {
    vi.mocked(v2).mockRejectedValue(new Error("connection closed"));
    const { result } = renderHook(() => useCreateAdminRunForMapping(), { wrapper: wrapper() });
    await act(async () => {
      await expect(
        result.current.mutateAsync({ id: 2, lookbackHours: 24, mappingEtags: ['"shown"'] }),
      ).rejects.toThrow("connection closed");
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10000);
    });
    expect(v2).toHaveBeenCalledTimes(1);
    expect(vi.mocked(v2).mock.calls[0]?.[1]?.body).toEqual({
      lookback_hours: 24,
      mapping_etags: ['"shown"'],
    });
  });
});
