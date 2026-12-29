import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider, onlineManager } from "@tanstack/react-query";
import { act, cleanup, renderHook } from "@testing-library/react";
import { createElement, type ReactNode } from "react";
import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
import { captureNotificationAuthority, notificationScope } from "@/api/v2/notifications";
import { notificationKeys } from "./keys";
import { useRequestEmailNotificationAddress } from "./notifications";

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
function harness() {
  const client = new QueryClient();
  const hook = renderHook(() => useRequestEmailNotificationAddress(), {
    wrapper: ({ children }: { children: ReactNode }) =>
      createElement(QueryClientProvider, { client }, children),
  });
  return { client, ...hook };
}
function response(id: string, current = true) {
  return new Response(
    JSON.stringify({ verification_id: id, expires_at: "2030-01-01T00:00:00Z", current }),
    { status: 200, headers: { "Content-Type": "application/json" } },
  );
}
function body(options: RequestInit | undefined) {
  return JSON.parse(String(options?.body)) as { verification_id: string; email: string };
}
it("retains uncertain intent and invalidates only its authority cache", async () => {
  const { client, result } = harness();
  const key = [
    ...notificationKeys.emailPreferences(),
    notificationScope(captureNotificationAuthority()),
  ];
  const other = [...notificationKeys.emailPreferences(), "other"];
  client.setQueryData(key, { pending_email: "" });
  client.setQueryData(other, { pending_email: "other" });
  const fetch = vi
    .fn<typeof globalThis.fetch>()
    .mockRejectedValueOnce(new TypeError("connection lost"))
    .mockImplementation(async (_u, o) => response(body(o).verification_id));
  vi.stubGlobal("fetch", fetch);
  await act(async () => {
    await expect(result.current.mutateAsync(" address@example.test ")).rejects.toThrow();
  });
  await act(async () => {
    await result.current.mutateAsync("address@example.test");
  });
  expect(fetch).toHaveBeenCalledTimes(2);
  expect(fetch.mock.calls[0]![1]?.body).toBe(fetch.mock.calls[1]![1]?.body);
  expect(body(fetch.mock.calls[0]![1]).email).toBe("address@example.test");
  expect(fetch.mock.calls[1]![1]?.method).toBe("PUT");
  expect(String(fetch.mock.calls[1]![0])).toContain(
    "/api/v2/notifications/email-preferences/address",
  );
  expect(client.getQueryState(key)?.isInvalidated).toBe(true);
  expect(client.getQueryState(other)?.isInvalidated).toBe(false);
  expect(client.getQueryData(key)).toEqual({ pending_email: "" });
  await act(async () => {
    await result.current.mutateAsync("address@example.test");
  });
  expect(body(fetch.mock.calls[2]![1]).verification_id).not.toBe(
    body(fetch.mock.calls[1]![1]).verification_id,
  );
  client.clear();
});
