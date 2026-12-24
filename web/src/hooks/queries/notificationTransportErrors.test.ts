import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, renderHook } from "@testing-library/react";
import { createElement, type ReactNode } from "react";
import { toast } from "sonner";
import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
import { useDiscordLinkInit, useRequestEmailNotificationAddress } from "./notifications";
import { useUpdateNotificationWebhook } from "./notificationWebhooks";

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("account");
  setProfileId("owner");
  setProfileToken(null);
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

function renderWithClient<T>(useHook: () => T) {
  const client = new QueryClient();
  return renderHook(useHook, {
    wrapper: ({ children }: { children: ReactNode }) =>
      createElement(QueryClientProvider, { client }, children),
  }).result;
}

const problem = () =>
  new Response(
    JSON.stringify({
      type: "https://siloserver.org/docs/api/v2/problems/conflict",
      title: "Conflict",
      status: 409,
      detail: "The server's own reason.",
    }),
    { status: 409, headers: { "Content-Type": "application/problem+json" } },
  );

it.each([
  {
    action: "webhook update",
    useSend: () => {
      const { mutateAsync } = useUpdateNotificationWebhook();
      return () => mutateAsync({ id: "hook", etag: '"1"', name: "updated" });
    },
    text: "Failed to update webhook",
  },
  {
    action: "email verification",
    useSend: () => {
      const { mutateAsync } = useRequestEmailNotificationAddress();
      return () => mutateAsync("viewer@example.test");
    },
    text: "Failed to queue verification request",
  },
  {
    action: "Discord link",
    useSend: () => {
      const { mutateAsync } = useDiscordLinkInit();
      return () => mutateAsync();
    },
    text: "Failed to start Discord link",
  },
])("$action names the action unless the server answered", async ({ useSend, text }) => {
  const error = vi.spyOn(toast, "error");
  const fetch = vi.fn().mockRejectedValueOnce(new TypeError("Failed to fetch"));
  fetch.mockResolvedValueOnce(new Response("<html>502</html>", { status: 502 }));
  fetch.mockResolvedValueOnce(problem());
  vi.stubGlobal("fetch", fetch);
  const result = renderWithClient<() => Promise<unknown>>(useSend);

  for (let i = 0; i < 3; i += 1) {
    await act(async () => {
      await result.current().catch(() => undefined);
    });
  }

  expect(error.mock.calls.map(([message]) => message)).toEqual([
    text,
    text,
    "The server's own reason.",
  ]);
});
