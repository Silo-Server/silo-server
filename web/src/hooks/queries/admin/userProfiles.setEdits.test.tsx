// @vitest-environment jsdom
// The "Changed on this server" card reads its list once and doesn't poll, so
// a profile write on the same tab must refetch it: an administrator's edit of
// a profile from the person's app adds an override, and a delete hides the
// profile, both of which the card has to show.
import { createElement, type ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId, setRefreshToken } from "@/api/client";
import { useClearAdminUserProfileSetEdit } from "./userProfiles";

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

beforeEach(() => {
  setAccessToken("synthetic-access");
  setRefreshToken("synthetic-refresh");
  setProfileId("profile-admin");
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

// The hook the card clears through never sends an override clear without
// the etag of a record the owner was shown: with none, or with "*", it sends
// nothing and fails.
it.each([[""], ["*"], [" * "]])("sends no override clear with the etag %j", async (etag) => {
  const sent: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const request =
        input instanceof Request
          ? input
          : new Request(new URL(String(input), "http://silo.test"), init);
      sent.push(`${request.method} ${new URL(request.url).pathname}`);
      return new Response(JSON.stringify({ edits: [] }), {
        headers: { "Content-Type": "application/json" },
      });
    }),
  );
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const wrapper = ({ children }: { children: ReactNode }) =>
    createElement(QueryClientProvider, { client }, children);
  const { result } = renderHook(() => useClearAdminUserProfileSetEdit(7), { wrapper });
  act(() => result.current.mutate({ kind: "override", profileId: "p-kid", field: "pin", etag }));
  await waitFor(() => expect(result.current.isError).toBe(true));
  expect(sent.filter((line) => line.startsWith("PATCH"))).toEqual([]);
});
