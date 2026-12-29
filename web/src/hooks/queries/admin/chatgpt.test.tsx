import { act, renderHook, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import {
  setAccessToken,
  setProfileId,
  setProfileToken,
  StaleApiRequestContextError,
} from "@/api/client";
import {
  useCompleteChatGPTLogin,
  useSelectChatGPTAccount,
  useAdminAICapabilities,
  useChatGPTStatus,
  useChatGPTModels,
} from "./chatgpt";

const request = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/request", () => ({ v2: request }));
afterEach(() => vi.unstubAllGlobals());
beforeEach(() => {
  request.mockReset();
  setAccessToken("account-a");
  setProfileId("profile-a");
  setProfileToken(null);
});

it("keeps bearer and PIN credentials out of query keys while fencing PIN changes", async () => {
  setAccessToken("synthetic-bearer-secret");
  setProfileToken("synthetic-pin-secret");
  request.mockResolvedValue({});
  const client = new QueryClient();
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={client}>{children}</QueryClientProvider>
  );
  const { rerender } = renderHook(
    () => {
      useAdminAICapabilities("gpt-6-luna");
      useChatGPTStatus(false);
      useChatGPTModels("account-a", true);
    },
    { wrapper },
  );
  await waitFor(() => expect(request).toHaveBeenCalledTimes(3));
  const oldKeys = client
    .getQueryCache()
    .getAll()
    .map((q) => q.queryKey);
  expect(JSON.stringify(oldKeys)).not.toContain("synthetic-bearer-secret");
  expect(JSON.stringify(oldKeys)).not.toContain("synthetic-pin-secret");
  expect(request.mock.calls[0]?.[1]?.profileContext).toMatchObject({
    accessToken: "synthetic-bearer-secret",
    profileToken: "synthetic-pin-secret",
  });
  setProfileToken("next-pin-secret");
  rerender();
  await waitFor(() => expect(request).toHaveBeenCalledTimes(6));
  const nextKeys = client
    .getQueryCache()
    .getAll()
    .map((q) => q.queryKey);
  expect(nextKeys).toHaveLength(6);
  expect(JSON.stringify(nextKeys)).not.toContain("next-pin-secret");
});

it.each([
  ["complete", useCompleteChatGPTLogin],
  ["select", useSelectChatGPTAccount],
] as const)(
  "rejects a stale %s result without invalidating the next authority",
  async (_name, hook) => {
    const client = new QueryClient();
    const invalidate = vi.spyOn(client, "invalidateQueries");
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    );
    let resolve!: (value: object) => void;
    request.mockImplementation(
      () =>
        new Promise((done) => {
          resolve = done;
        }),
    );
    const { result, rerender } = renderHook(
      () => {
        const mutation = hook();
        return { mutateAsync: (input: string): Promise<unknown> => mutation.mutateAsync(input) };
      },
      { wrapper },
    );
    let pending!: Promise<unknown>;
    act(() => {
      pending = result.current.mutateAsync("fixture");
    });
    const rejected = expect(pending).rejects.toBeInstanceOf(StaleApiRequestContextError);
    await vi.waitFor(() => expect(request).toHaveBeenCalledOnce());
    expect(request.mock.calls[0]?.[1]).toMatchObject({
      profileContext: { profileId: "profile-a", accessToken: "account-a" },
    });
    setProfileId("profile-b");
    rerender();
    await act(async () => {
      resolve({});
      await rejected;
    });
    expect(invalidate).not.toHaveBeenCalled();
  },
);
