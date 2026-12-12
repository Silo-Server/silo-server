// @vitest-environment jsdom
import { adminKeys } from "../keys";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, renderHook } from "@testing-library/react";
import { type ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { v2 } from "@/api/v2/request";
import { useAdminHistoryImportRuns, useCreateAdminRunForMapping } from "./history-import-admin";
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

  it("never retries an ambiguous start despite client mutation retry defaults", async () => {
    vi.mocked(v2).mockRejectedValue(new Error("connection closed"));
    const { result } = renderHook(() => useCreateAdminRunForMapping(), { wrapper: wrapper() });
    await act(async () => {
      await expect(result.current.mutateAsync({ id: 2 })).rejects.toThrow("connection closed");
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10000);
    });
    expect(v2).toHaveBeenCalledTimes(1);
  });
});
