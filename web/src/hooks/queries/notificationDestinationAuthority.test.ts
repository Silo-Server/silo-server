// Webhook and server-channel hooks each carry their own authority fence, so
// every hook keeps its own row.
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider, onlineManager } from "@tanstack/react-query";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { createElement, type ReactNode } from "react";
import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
import {
  useDeleteServerNotificationChannel,
  useRotateServerNotificationChannelSecret,
  useUpdateServerNotificationChannel,
} from "./admin/serverNotificationChannels";
import {
  useRotateNotificationWebhookSecret,
  useUpdateNotificationWebhook,
} from "./notificationWebhooks";

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("account");
  setProfileId("owner");
  setProfileToken(null);
});
afterEach(() => {
  onlineManager.setOnline(true);
  cleanup();
  vi.unstubAllGlobals();
});

type Mutation = { isPaused: boolean };
type Row = { name: string; useHook: () => Mutation; send: (hook: Mutation) => Promise<unknown> };
function row<T extends Mutation>(useHook: () => T, send: (hook: T) => Promise<unknown>): Row {
  return { name: useHook.name, useHook, send: send as (hook: Mutation) => Promise<unknown> };
}
it.each([
  row(useRotateServerNotificationChannelSecret, (h) => h.mutateAsync("original-id")),
  row(useRotateNotificationWebhookSecret, (h) => h.mutateAsync("original-id")),
  row(useUpdateServerNotificationChannel, (h) =>
    h.mutateAsync({ id: "original-id", name: "updated" }),
  ),
  row(useUpdateNotificationWebhook, (h) =>
    h.mutateAsync({ id: "original-id", etag: '"original"', name: "updated" }),
  ),
  row(useDeleteServerNotificationChannel, (h) => h.mutateAsync("original-id")),
])("$name refuses a paused mutation after authority replacement", async ({ useHook, send }) => {
  const client = new QueryClient();
  const fetch = vi.fn();
  vi.stubGlobal("fetch", fetch);
  const { result, rerender } = renderHook(() => useHook(), {
    wrapper: ({ children }: { children: ReactNode }) =>
      createElement(QueryClientProvider, { client }, children),
  });
  onlineManager.setOnline(false);
  let completion: Promise<unknown>;
  act(() => {
    completion = send(result.current).catch((error) => error);
  });
  await waitFor(() => expect(result.current.isPaused).toBe(true));
  setProfileToken("replacement-pin");
  rerender();
  await act(async () => {
    onlineManager.setOnline(true);
    await client.resumePausedMutations();
    await completion;
  });
  expect(fetch).not.toHaveBeenCalled();
  client.clear();
});
