// @vitest-environment jsdom
import { historyImportKeys } from "./keys";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, renderHook } from "@testing-library/react";
import { createElement, type ReactNode } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { v2 } from "@/api/v2/request";
import { useCreateHistoryImportRun, useHistoryImportRun } from "./history-import";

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
});
